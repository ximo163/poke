// Package wire 是节点之间的通信：消息格式、加密、收发。
package wire

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ximo163/poke/internal/metrics"
)

const (
	maxBody        = 256 << 10
	connectTimeout = 3 * time.Second
	addrTimeout    = 5 * time.Second // 含建立连接
)

// Report 是一个节点对自己和其他节点的描述，心跳的请求和响应都是它。
type Report struct {
	From      string          `json:"from"`
	SentMs    int64           `json:"sent_ms"`
	NetOK     bool            `json:"net_ok"`     // 自己能访问外网
	CanNotify bool            `json:"can_notify"` // 自己能发 Telegram
	Metrics   *metrics.Sample `json:"metrics,omitempty"`
	Problems  []Problem       `json:"problems,omitempty"` // 本机的问题
	Views     map[string]View `json:"views,omitempty"`    // 看其他节点是什么状态
	Announced []Problem       `json:"announced,omitempty"`
	DailySent string          `json:"daily_sent,omitempty"` // 最近一次发日报的日期
}

// Problem 是一个还没恢复的问题。
type Problem struct {
	Node   string `json:"node"`
	Key    string `json:"key"`
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	Since  int64  `json:"since"`           // unix 秒
	Quiet  bool   `json:"quiet,omitempty"` // 结束时不用发恢复消息
	// 严重程度，越大越糟，只和同一个问题自己比；0 表示不分轻重
	Value float64 `json:"value,omitempty"`
}

// ID 在整个集群里唯一。
func (p Problem) ID() string { return p.Node + "/" + p.Key }

type Status string

const (
	Up      Status = "up"
	Down    Status = "down"
	Unknown Status = "unknown" // 刚启动或自己刚恢复联网，还不能下结论
)

type View struct {
	Status    Status `json:"status"`
	CanNotify bool   `json:"can_notify,omitempty"`
}

// Failure 是连不上对方时的表现，用来区分整机失联、假死和进程没跑。
type Failure string

const (
	Unreachable Failure = "unreachable" // 连接超时或没有路由
	Refused     Failure = "refused"     // 对方内核拒绝连接：机器活着，端口没人听
	Hung        Failure = "hung"        // 能建立连接但不回应：内核活着，进程卡住
	Rejected    Failure = "rejected"    // 有回应但不是同一套 poke
)

type AskError struct {
	Failure Failure
	Err     error
}

func (e *AskError) Error() string { return fmt.Sprintf("%s: %v", e.Failure, e.Err) }

// Sealer 加密并校验消息，密钥由配置里的 secret 得出。
type Sealer struct{ aead cipher.AEAD }

func NewSealer(secret string) *Sealer {
	key := sha256.Sum256([]byte(secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		panic(err) // 密钥长度固定，不会发生
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return &Sealer{aead}
}

func (s *Sealer) seal(v any, bind []byte) ([]byte, error) {
	plain, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, s.aead.NonceSize())
	rand.Read(nonce)
	return s.aead.Seal(nonce, nonce, plain, bind), nil
}

func (s *Sealer) open(b []byte, v any, bind []byte) error {
	n := s.aead.NonceSize()
	if len(b) < n {
		return errors.New("消息太短")
	}
	plain, err := s.aead.Open(nil, b[:n], b[n:], bind)
	if err != nil {
		return errors.New("密钥不一致或消息被改过")
	}
	return json.Unmarshal(plain, v)
}

var requestBind = []byte("poke request")

// 响应绑定到请求的随机数，旧响应不能拿来冒充新的，也就不要求两边时钟一致。
func responseBind(request []byte) []byte {
	return append([]byte("poke response "), request[:12]...)
}

// Client 向其他节点发心跳。
type Client struct {
	sealer *Sealer
	port   int
	http   *http.Client
}

func NewClient(s *Sealer, port int) *Client {
	return &Client{sealer: s, port: port, http: &http.Client{Transport: &http.Transport{
		// 每次都重新建立连接，才能分清对方是整机失联还是进程卡住
		DisableKeepAlives: true,
		DialContext:       (&net.Dialer{Timeout: connectTimeout}).DialContext,
	}}}
}

// Ask 同时尝试各个地址，返回最先得到的报告和走通的地址。
// mine 为 nil 时只查询，对方不会把这次请求当成心跳。
func (c *Client) Ask(ctx context.Context, addrs []string, mine *Report) (*Report, string, error) {
	type result struct {
		report *Report
		addr   string
		err    *AskError
	}
	results := make(chan result, len(addrs))
	for _, a := range addrs {
		go func() {
			r, err := c.askOne(ctx, net.JoinHostPort(a, strconv.Itoa(c.port)), mine)
			results <- result{r, a, err}
		}()
	}
	var failed *AskError
	for range addrs {
		r := <-results
		if r.err == nil {
			return r.report, r.addr, nil
		}
		// 说明“机器还活着”的那个结果更有用
		if failed == nil || failed.Failure == Unreachable {
			failed = r.err
		}
	}
	return nil, "", failed
}

func (c *Client) askOne(ctx context.Context, hostport string, mine *Report) (*Report, *AskError) {
	body, err := c.sealer.seal(mine, requestBind)
	if err != nil {
		return nil, &AskError{Rejected, err}
	}
	ctx, cancel := context.WithTimeout(ctx, addrTimeout)
	defer cancel()
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+hostport+"/", bytes.NewReader(body))
	if err != nil {
		return nil, &AskError{Unreachable, err}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &AskError{classify(err, connected.Load()), err}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, &AskError{Hung, err}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &AskError{Rejected, fmt.Errorf("HTTP %d", resp.StatusCode)}
	}
	var r Report
	if err := c.sealer.open(b, &r, responseBind(body)); err != nil {
		return nil, &AskError{Rejected, err}
	}
	return &r, nil
}

func classify(err error, connected bool) Failure {
	switch {
	case connected:
		return Hung
	case errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, wsaConnRefused):
		return Refused
	default:
		return Unreachable
	}
}

// Windows 的“拒绝连接”错误码，只在本机开发测试时用到。
const wsaConnRefused = syscall.Errno(10061)

// Handler 收心跳。receive 只在请求是对方的心跳时调用；reply 给出本机当前的报告。
func Handler(s *Sealer, receive func(*Report), reply func() *Report) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
		if err != nil {
			return
		}
		var in *Report
		if s.open(body, &in, requestBind) != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if in != nil {
			receive(in)
		}
		out, err := s.seal(reply(), responseBind(body))
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Write(out)
	})
}
