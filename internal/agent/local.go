package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ximo163/poke/internal/config"
	"github.com/ximo163/poke/internal/metrics"
	"github.com/ximo163/poke/internal/wire"
)

// 开机后这段时间内会提示“刚重启过”。
const rebootNotice = 10 * time.Minute

// finding 是某一刻看到的异常；持续够久才成为 Problem。
type finding struct {
	key, title, detail string
	after              time.Duration
	quiet              bool
}

// sustainer 过滤一闪而过的异常。
type sustainer struct{ since map[string]time.Time }

func (s *sustainer) update(node string, now time.Time, found []finding) []wire.Problem {
	next := map[string]time.Time{}
	var out []wire.Problem
	for _, f := range found {
		start, ok := s.since[f.key]
		if !ok {
			start = now
		}
		next[f.key] = start
		if now.Sub(start) >= f.after {
			out = append(out, wire.Problem{Node: node, Key: f.key, Title: f.title,
				Detail: f.detail, Since: start.Unix(), Quiet: f.quiet})
		}
	}
	s.since = next
	return out
}

// resourceFindings 把一次采样和阈值比较。
func resourceFindings(m *metrics.Sample, limits map[string]float64, after time.Duration) []finding {
	var out []finding
	over := func(limit string, value float64, key, title, detail string) {
		if l := limits[limit]; l > 0 && value >= l {
			out = append(out, finding{key: key, title: title, detail: detail, after: after})
		}
	}
	if l := limits[config.MemAvailablePct]; l > 0 && pct(m.MemAvailable, m.MemTotal) < l {
		out = append(out, finding{key: "memory", title: "内存快用完了", after: after,
			detail: fmt.Sprintf("可用 %s，共 %s", size(m.MemAvailable), size(m.MemTotal))})
	}
	over(config.SwapOfRAMPct, pct(m.SwapUsed, m.MemTotal), "swap", "物理内存不够用，大量数据挤在 Swap",
		fmt.Sprintf("Swap 已用 %s，物理内存只有 %s。这样长期运行容易整机假死", size(m.SwapUsed), size(m.MemTotal)))
	over(config.MemStallPct, m.MemStall, "mem-stall", "进程在排队等内存",
		fmt.Sprintf("最近一分钟有 %.0f%% 的时间所有进程都停下来等内存，这是假死的前兆", m.MemStall))
	over(config.BlockedProcs, float64(m.Blocked), "blocked", "多个进程卡在磁盘读写",
		fmt.Sprintf("%d 个进程处于 D 状态", m.Blocked))
	over(config.LoadPerCPU, m.Load1/float64(m.CPUs), "load", "负载过高",
		fmt.Sprintf("1 分钟负载 %.1f，共 %d 核", m.Load1, m.CPUs))
	for _, d := range m.Disks {
		over(config.DiskPct, d.UsedPct, "disk "+d.Mount, "磁盘快满了", fmt.Sprintf("%s 已用 %.0f%%", d.Mount, d.UsedPct))
		over(config.DiskPct, d.InodePct, "inode "+d.Mount, "磁盘 inode 快用完了", fmt.Sprintf("%s 已用 %.0f%%", d.Mount, d.InodePct))
	}
	if up := time.Duration(m.UptimeSec) * time.Second; up < rebootNotice {
		out = append(out, finding{key: "rebooted", title: "刚重启过",
			detail: "开机 " + span(up), quiet: true})
	}
	return out
}

// checkFindings 执行业务检查。
func checkFindings(ctx context.Context, checks []config.Check, after time.Duration) []finding {
	errs := make([]error, len(checks))
	var wg sync.WaitGroup
	for i, k := range checks {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if k.Container != "" {
				errs[i] = checkContainer(ctx, k.Container)
			} else {
				errs[i] = checkTCP(ctx, k.TCP)
			}
		})
	}
	wg.Wait()
	var out []finding
	for i, k := range checks {
		if errs[i] != nil {
			out = append(out, finding{key: "check " + k.Name, title: k.Name + " 不正常", detail: errs[i].Error(), after: after})
		}
	}
	return out
}

func checkTCP(ctx context.Context, addr string) error {
	conn, err := new(net.Dialer).DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("连不上 %s", addr)
	}
	return conn.Close()
}

var dockerClient = &http.Client{Transport: &http.Transport{
	DisableKeepAlives: true,
	DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", "/var/run/docker.sock")
	},
}}

func checkContainer(ctx context.Context, name string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/containers/"+url.PathEscape(name)+"/json", nil)
	if err != nil {
		return err
	}
	resp, err := dockerClient.Do(req)
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("dockerd 没有响应")
	}
	if err != nil {
		return errors.New("连不上 dockerd")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return errors.New("没有这个容器")
	}
	var c struct {
		State struct {
			Status string
			Health *struct{ Status string }
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&c); err != nil {
		return fmt.Errorf("dockerd 返回 HTTP %d", resp.StatusCode)
	}
	if c.State.Status != "running" {
		return fmt.Errorf("容器状态是 %s", c.State.Status)
	}
	if c.State.Health != nil && c.State.Health.Status == "unhealthy" {
		return errors.New("容器健康检查不通过")
	}
	return nil
}

// kernelLog 记住最近出现过的内核报错。
type kernelLog struct {
	mu   sync.Mutex
	seen map[string]*kernelSeen
}

type kernelSeen struct {
	title, line string
	count       int
	last        time.Time
}

func (k *kernelLog) add(line string, now time.Time) {
	e, ok := metrics.MatchKernel(line)
	if !ok {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.seen == nil {
		k.seen = map[string]*kernelSeen{}
	}
	s := k.seen[e.Key]
	if s == nil {
		s = &kernelSeen{title: e.Title}
		k.seen[e.Key] = s
	}
	s.line, s.last = line, now
	s.count++
}

func (k *kernelLog) findings(now time.Time, hold time.Duration) []finding {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []finding
	for key, s := range k.seen {
		if now.Sub(s.last) > hold {
			delete(k.seen, key)
			continue
		}
		out = append(out, finding{key: key, title: "内核报错：" + s.title,
			detail: fmt.Sprintf("已出现 %d 次，最近一条：%s", s.count, strings.TrimSpace(s.line))})
	}
	return out
}

func pct(part, total uint64) float64 {
	if total == 0 {
		return 0
	}
	return 100 * float64(part) / float64(total)
}

func size(b uint64) string {
	if b >= 1<<30 {
		return fmt.Sprintf("%.1fG", float64(b)/(1<<30))
	}
	return fmt.Sprintf("%dM", b>>20)
}

func span(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d 秒", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 小时 %d 分钟", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%d 天 %d 小时", int(d.Hours())/24, int(d.Hours())%24)
	}
}
