package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ximo163/poke/internal/config"
)

// 三个节点走真实的 TCP 连接互相监视，消息发到假的 Telegram。
func TestAgentsOverRealNetwork(t *testing.T) {
	if testing.Short() {
		t.Skip("要跑二十多秒")
	}
	var mu sync.Mutex
	var sent []string
	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct{ Text string }
		json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		sent = append(sent, m.Text)
		mu.Unlock()
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer tg.Close()
	waitFor := func(parts ...string) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			mu.Lock()
			for _, s := range sent {
				ok := true
				for _, p := range parts {
					ok = ok && strings.Contains(s, p)
				}
				if ok {
					mu.Unlock()
					return
				}
			}
			mu.Unlock()
		}
		t.Fatalf("没等到含 %q 的消息，收到的是：\n%s", parts, strings.Join(sent, "\n---\n"))
	}

	hosts := map[string]string{"a": "127.0.0.1", "b": "127.0.0.2", "c": "127.0.0.3"}
	first, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := first.Addr().(*net.TCPAddr).Port
	listen := func(name string) net.Listener {
		ln, err := net.Listen("tcp", fmt.Sprintf("%s:%d", hosts[name], port))
		if err != nil {
			t.Skipf("这个系统不能监听 %s：%v", hosts[name], err)
		}
		return ln
	}
	start := func(name string, ln net.Listener) (stop func()) {
		cfg, err := config.Parse(fmt.Appendf(nil, `
self: %s
secret: %s
port: %d
telegram: {token: t, chat_id: "1", api: %q}
daily_report: {at: "off"}
self_check: {ips: [%q], domains: ["127.0.0.1"]}
nodes:
  - {name: a, addrs: [127.0.0.1]}
  - {name: b, addrs: [127.0.0.2]}
  - {name: c, addrs: [127.0.0.3]}
`, name, strings.Repeat("s", 32), port, tg.URL, tg.Listener.Addr().String()))
		if err != nil {
			t.Fatal(err)
		}
		// 比配置允许的更短，只为让测试快点跑完
		cfg.Timing.Interval, cfg.Timing.DownAfter, cfg.Timing.ClearAfter = time.Second, 8*time.Second, 2*time.Second
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); serve(ctx, cfg, ln) }()
		return func() { cancel(); <-done }
	}

	stopA := start("a", first)
	stopB := start("b", listen("b"))
	defer stopB()
	stopC := start("c", listen("c"))
	time.Sleep(3 * time.Second)

	stopC() // 程序退出，端口没人监听
	waitFor("🔴 c：poke 没在运行", "a、b", "— a 汇报")

	time.Sleep(3 * time.Second) // 让 b 知道 a 已经报过 c

	stopA() // 主节点也停了，并且变成“能连上但不回应”
	hung := listen("a")
	defer hung.Close()
	waitFor("🔴 a：疑似假死", "b 汇报（主节点 a 失联，临时接管）")

	stopC = start("c", listen("c"))
	defer stopC()
	waitFor("🟢 c：已恢复")
}
