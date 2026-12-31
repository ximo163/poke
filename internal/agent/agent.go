// Package agent 是常驻在每台机器上的监控程序。
package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ximo163/poke/internal/config"
	"github.com/ximo163/poke/internal/metrics"
	"github.com/ximo163/poke/internal/netcheck"
	"github.com/ximo163/poke/internal/telegram"
	"github.com/ximo163/poke/internal/wire"
)

const (
	resolvConf = "/etc/resolv.conf"
	staleAfter = time.Minute // 这么久采集不到数据就算异常
)

type agent struct {
	cfg     *config.Config
	engine  *Engine
	client  *wire.Client
	checker *netcheck.Checker
	tg      *telegram.Client
	limits  map[string]float64
	kernel  kernelLog
	sustain sustainer
	sampler sampler
	history history // 本机的

	lastWatchdog time.Time
}

// Run 一直运行到 ctx 取消。
func Run(ctx context.Context, cfg *config.Config) error {
	if cfg.Self == "" {
		return errors.New("配置里没有 self。这份配置是给 poke deploy 用的，常驻程序要用装到机器上的那份")
	}
	ln, err := net.Listen("tcp", ":"+strconv.Itoa(cfg.Port))
	if err != nil {
		return err
	}
	serve(ctx, cfg, ln)
	return nil
}

func serve(ctx context.Context, cfg *config.Config, ln net.Listener) {
	sealer := wire.NewSealer(cfg.Secret)
	checker := netcheck.New(cfg.SelfCheck, telegram.HostPort(cfg.Telegram))
	a := &agent{
		cfg:     cfg,
		engine:  NewEngine(cfg, time.Now()),
		client:  wire.NewClient(sealer, cfg.Port),
		checker: checker,
		tg:      telegram.New(cfg.Telegram, checker.DialContext),
		limits:  cfg.LimitsFor(cfg.Self),
		sampler: sampler{done: time.Now(), first: make(chan struct{})},
	}

	go func() {
		for ctx.Err() == nil {
			a.engine.Alive(time.Now())
			time.Sleep(time.Second)
		}
	}()
	go a.sampler.run(ctx, cfg.Timing.Interval)
	go func() {
		err := metrics.FollowKernel("/dev/kmsg", func(line string) { a.kernel.add(line, time.Now()) })
		log.Printf("不能监视内核日志，其他检查不受影响：%v", err)
	}()

	srv := &http.Server{
		Handler: wire.Handler(sealer,
			func(r *wire.Report) { a.engine.Heard(r, time.Now()) },
			func() *wire.Report { return a.engine.Report(time.Now()) }),
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
		ErrorLog:     log.New(io.Discard, "", 0), // 端口对公网开放，扫描器会刷屏
	}
	// 先自检再对外应答，否则别的节点会以为本机发不了 Telegram 而抢着汇报。
	// 限时是因为有目标不通或磁盘卡住时会很慢，而别的节点正等着应答
	first, cancel := context.WithTimeout(ctx, 3*time.Second)
	net := checker.Run(first)
	select {
	case <-a.sampler.first:
	case <-first.Done():
	}
	cancel()
	sample, _ := a.sampler.latest(time.Now())
	a.engine.SetSelf(net, sample, nil)
	go srv.Serve(ln)
	defer srv.Close()

	log.Printf("%s 已启动，端口 %d，共 %d 个节点", cfg.Self, cfg.Port, len(cfg.Nodes))
	tick := time.NewTicker(cfg.Timing.Interval)
	defer tick.Stop()
	for {
		a.step(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (a *agent) step(ctx context.Context) {
	var (
		wg     sync.WaitGroup
		net    netcheck.Result
		checks []finding
	)
	wg.Go(func() { net = a.checker.Run(ctx) })
	wg.Go(func() {
		checks = checkFindings(ctx, a.cfg.Node(a.cfg.Self).Checks, a.cfg.Timing.CheckAfter)
	})
	mine := a.engine.Report(time.Now())
	for _, n := range a.cfg.Nodes {
		if n.Name == a.cfg.Self {
			continue
		}
		wg.Go(func() {
			r, _, err := a.client.Ask(ctx, n.Addrs, mine)
			var failure wire.Failure
			var ask *wire.AskError
			if errors.As(err, &ask) {
				failure = ask.Failure
			}
			a.engine.Answered(n.Name, r, failure, time.Now())
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return // 正在退出，刚才的失败不算数
	}

	now := time.Now()
	sample, found := a.sampler.latest(now)
	if sample != nil {
		a.history.add(now, sample)
		found = append(found, resourceFindings(sample, a.limits, a.cfg.Timing)...)
		found = append(found, a.history.trend(now, sample.MemTotal, a.limits[config.MemGrowthPct])...)
	}
	found = append(found, checks...)
	found = append(found, a.kernel.findings(now, a.cfg.Timing.KernelHold)...)
	blame(found, a.history.topUsers(now))
	found = append(found, a.netFindings(net)...)
	a.engine.SetSelf(net, sample, a.sustain.update(a.cfg.Self, now, found))

	if msg := a.engine.Step(now); msg != nil {
		err := a.tg.Send(ctx, msg.Text)
		msg.Done(err == nil, time.Now())
		if err != nil {
			log.Printf("发送失败：%v", err)
		} else {
			log.Printf("已发送：%s", strings.ReplaceAll(msg.Text, "\n", " | "))
		}
	}
	if a.cfg.WatchdogURL != "" && now.Sub(a.lastWatchdog) >= time.Minute && a.engine.Leader(now) == a.cfg.Self {
		a.lastWatchdog = now
		go a.pingWatchdog(ctx)
	}
}

func (a *agent) netFindings(r netcheck.Result) []finding {
	after := a.cfg.Timing.CheckAfter
	switch {
	case !r.NetOK:
		return []finding{{key: "net", title: "访问不了外网", after: after,
			detail: "这些都连不上：" + strings.Join(append(append([]string{}, a.cfg.SelfCheck.Domains...), a.cfg.SelfCheck.IPs...), "、")}}
	case !r.DNSOK:
		return []finding{{key: "dns", title: "域名解析坏了", after: after,
			detail: fmt.Sprintf("机器没挂，用 IP 能上网，但解析不了 %s\n%s",
				strings.Join(a.cfg.SelfCheck.Domains, "、"), netcheck.DNSHint(resolvConf))}}
	case !r.TelegramOK:
		return []finding{{key: "telegram", title: "连不上 Telegram", after: after, detail: "它没法发告警，由其他节点代发"}}
	}
	return nil
}

// pingWatchdog 告诉外部服务“监控还活着”。它收不到时会自己通知用户。
func (a *agent) pingWatchdog(ctx context.Context) {
	c := http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: a.checker.DialContext, DisableKeepAlives: true}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.WatchdogURL, nil)
	if err == nil {
		var resp *http.Response
		if resp, err = c.Do(req); err == nil {
			resp.Body.Close()
			return
		}
	}
	log.Printf("watchdog_url 访问失败：%v", err)
}

// sampler 在单独的协程里采样：磁盘卡死时读取可能一直不返回，不能拖住心跳。
type sampler struct {
	mu     sync.Mutex
	sample *metrics.Sample
	err    error
	done   time.Time     // 最近一次成功的时间
	first  chan struct{} // 第一次采样结束后关闭
}

func (s *sampler) run(ctx context.Context, every time.Duration) {
	var users []metrics.Usage
	var usersAt time.Time
	names := containerNames{}
	for first := true; ctx.Err() == nil; first = false {
		m, err := metrics.Read("/proc")
		if err == nil {
			if time.Since(usersAt) >= time.Minute { // 要逐个读进程，不用每次都做
				users, usersAt = metrics.ReadUsage("/proc"), time.Now()
				names.fill(ctx, users)
			}
			m.Users = users
		}
		s.mu.Lock()
		s.err = err
		if err == nil {
			s.sample, s.done = m, time.Now()
		}
		s.mu.Unlock()
		if first {
			close(s.first)
		}
		select {
		case <-ctx.Done():
		case <-time.After(every):
		}
	}
}

func (s *sampler) latest(now time.Time) (*metrics.Sample, []finding) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(s.done) <= staleAfter {
		return s.sample, nil
	}
	detail := "读取一直没有返回，磁盘可能卡住了"
	if s.err != nil {
		detail = s.err.Error()
	}
	return nil, []finding{{key: "sampler", title: "采集不到系统状态", detail: detail}}
}
