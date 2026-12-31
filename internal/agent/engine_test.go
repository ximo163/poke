package agent

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ximo163/poke/internal/config"
	"github.com/ximo163/poke/internal/metrics"
	"github.com/ximo163/poke/internal/netcheck"
	"github.com/ximo163/poke/internal/wire"
)

// cluster 用虚拟时钟模拟一组节点，按 Run 的顺序执行：心跳、自检、Step、发送。
type cluster struct {
	t     *testing.T
	now   time.Time
	names []string
	nodes map[string]*simNode
	cut   map[string]bool // "a>b" 表示 a 主动连不到 b
	sent  []string        // "发送者: 内容"
}

type simNode struct {
	cfg     *config.Config
	engine  *Engine
	on      bool // 机器开着
	frozen  bool // 开着但不运行
	net     bool
	dns     bool
	tg      bool
	fail    wire.Failure
	sample  metrics.Sample
	found   []finding
	sustain sustainer
}

func newCluster(t *testing.T, names ...string) *cluster {
	c := &cluster{t: t, now: time.Date(2026, 12, 31, 4, 0, 0, 0, time.UTC), names: names,
		nodes: map[string]*simNode{}, cut: map[string]bool{}}
	for _, self := range names {
		var y strings.Builder
		fmt.Fprintf(&y, "self: %s\nsecret: %s\ntelegram: {token: t, chat_id: 1}\nnodes:\n", self, strings.Repeat("x", 32))
		for i, n := range names {
			fmt.Fprintf(&y, "  - {name: %s, addrs: [10.0.0.%d]}\n", n, i+1)
		}
		cfg, err := config.Parse([]byte(y.String()))
		if err != nil {
			t.Fatal(err)
		}
		c.nodes[self] = &simNode{cfg: cfg, engine: NewEngine(cfg, c.now), on: true, net: true, dns: true, tg: true, fail: wire.Unreachable,
			sample: metrics.Sample{CPUs: 1, MemTotal: 950 << 20, MemAvailable: 50 << 20, UptimeSec: 9999}}
	}
	return c
}

func (c *cluster) reboot(name string) {
	n := c.nodes[name]
	n.on, n.engine, n.sustain = true, NewEngine(n.cfg, c.now), sustainer{}
}

func (c *cluster) reachable(from, to string) bool {
	a, b := c.nodes[from], c.nodes[to]
	return a.net && b.net && b.on && !b.frozen && !c.cut[from+">"+to]
}

func (c *cluster) run(d time.Duration) {
	for end := c.now.Add(d); c.now.Before(end); c.now = c.now.Add(10 * time.Second) {
		for _, name := range c.names {
			n := c.nodes[name]
			if !n.on || n.frozen {
				continue
			}
			n.engine.Alive(c.now)
			for _, to := range c.names {
				if to == name {
					continue
				}
				if !c.reachable(name, to) {
					n.engine.Answered(to, nil, c.nodes[to].fail, c.now)
					continue
				}
				mine, theirs := *n.engine.Report(c.now), *c.nodes[to].engine.Report(c.now)
				c.nodes[to].engine.Heard(&mine, c.now)
				n.engine.Answered(to, &theirs, "", c.now)
			}
			res := netcheck.Result{NetOK: n.net, DNSOK: n.net && n.dns, TelegramOK: n.net && n.tg}
			if n.net {
				res.Reached = []string{"1.1.1.1"}
			}
			sample := n.sample
			n.engine.SetSelf(res, &sample,
				n.sustain.update(name, c.now, n.found))
			if m := n.engine.Step(c.now); m != nil {
				ok := n.net && n.tg
				m.Done(ok, c.now)
				if ok {
					c.sent = append(c.sent, name+": "+m.Text)
				}
			}
		}
	}
}

// expect 核对从上次调用以来发出的消息：条数一致，并且每条都含有对应的全部片段。
func (c *cluster) expect(want ...[]string) {
	c.t.Helper()
	got := c.sent
	c.sent = nil
	if len(got) != len(want) {
		c.t.Fatalf("应发 %d 条，实发 %d 条：\n%s", len(want), len(got), strings.Join(got, "\n---\n"))
	}
	for i := range want {
		for _, w := range want[i] {
			if !strings.Contains(got[i], w) {
				c.t.Errorf("第 %d 条缺少 %q：\n%s", i+1, w, got[i])
			}
		}
	}
}

func msg(parts ...string) []string { return parts }

func TestHealthyClusterIsSilent(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	c.run(3 * time.Hour)
	c.expect()
}

func TestNodeDownAndBack(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	c.run(5 * time.Minute)
	c.nodes["c"].on = false
	c.run(50 * time.Second)
	c.expect() // 还没到 1 分钟
	c.run(40 * time.Second)
	c.expect(msg("a: 🔴 c：失联", "2 个节点都连不上它：a、b", "失联前的数据", "本机上网正常"))
	c.run(50 * time.Minute)
	c.expect()
	c.run(20 * time.Minute)
	c.expect(msg("a: 🔁 还没恢复", "c：失联"))
	c.reboot("c")
	c.run(5 * time.Minute)
	c.expect(msg("a: 🟢 c：已恢复"))
}

func TestMainDownThenNextTakesOver(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	c.run(5 * time.Minute)
	c.nodes["a"].on = false
	c.run(5 * time.Minute)
	c.expect(msg("b: 🔴 a：失联", "主节点 a 失联，临时接管"))

	c.nodes["b"].on = false // 接管的也挂了
	c.run(5 * time.Minute)
	c.expect(msg("c: 🔴 b：失联")) // a 失联 b 已经报过，不重复

	c.reboot("a")
	c.reboot("b")
	c.run(5 * time.Minute)
	got := strings.Join(c.sent, "\n")
	for _, w := range []string{"🟢 a：已恢复", "🟢 b：已恢复"} {
		if strings.Count(got, w) != 1 {
			t.Errorf("%q 应出现一次：\n%s", w, got)
		}
	}
	if l := c.nodes["c"].engine.Leader(c.now); l != "a" {
		t.Errorf("a 恢复后应由 a 汇报，现在是 %q", l)
	}
}

// 用户点名的场景：一台自己断网，不能说别人都挂了。
func TestIsolatedMainBlamesNobody(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	c.run(5 * time.Minute)
	c.nodes["a"].net = false
	c.run(10 * time.Minute)
	c.expect(msg("b: 🔴 a：失联"))
	c.nodes["a"].net = true
	c.run(10 * time.Minute)
	c.expect(msg("b: 🟢 a：已恢复"))
}

// 恢复联网的瞬间，别的节点还没回应，也不能误报。
func TestNetworkBackBeforePeersAnswer(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	c.run(5 * time.Minute)
	c.nodes["a"].net = false
	c.run(10 * time.Minute)
	c.sent = nil
	c.nodes["a"].net = true
	for _, l := range []string{"a>b", "a>c", "b>a", "c>a"} {
		c.cut[l] = true
	}
	c.run(40 * time.Second)
	c.expect()
	clear(c.cut)
	c.run(10 * time.Minute)
	c.expect(msg("b: 🟢 a：已恢复"))
}

// 用户点名的场景：一台的域名解析坏了，它没挂，别人也没挂。
func TestBrokenDNSIsReportedAsDNS(t *testing.T) {
	for _, broken := range []string{"a", "c"} {
		c := newCluster(t, "a", "b", "c")
		c.run(5 * time.Minute)
		c.nodes[broken].dns = false
		c.nodes[broken].found = []finding{{key: "dns", title: "域名解析坏了", after: time.Minute}}
		c.run(10 * time.Minute)
		c.expect(msg("a: 🔴 " + broken + "：域名解析坏了"))
		c.nodes[broken].dns, c.nodes[broken].found = true, nil
		c.run(10 * time.Minute)
		c.expect(msg("a: 🟢 " + broken + "：已恢复"))
	}
}

func TestLinkProblemIsNotDown(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	c.run(5 * time.Minute)
	c.cut["a>c"], c.cut["c>a"] = true, true
	c.run(20 * time.Minute)
	c.expect(msg("a: 🔴 c：部分节点连不上它", "a 连不上，但 b 连得上"))
	clear(c.cut)
	c.run(5 * time.Minute)
	c.expect(msg("a: 🟢 c：已恢复"))
}

// 只要有一个方向通，就说明对方活着。
func TestOneWayFirewallIsFine(t *testing.T) {
	c := newCluster(t, "a", "b")
	c.cut["a>b"] = true
	c.run(30 * time.Minute)
	c.expect()
}

func TestMainCutFromOneNodeDoesNotSplit(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	c.run(5 * time.Minute)
	c.cut["a>b"], c.cut["b>a"] = true, true
	c.run(20 * time.Minute)
	c.expect(msg("a: 🔴 b：部分节点连不上它")) // b 不抢着汇报
}

func TestTwoNodesPartitioned(t *testing.T) {
	c := newCluster(t, "a", "b")
	c.run(5 * time.Minute)
	c.cut["a>b"], c.cut["b>a"] = true, true
	c.run(10 * time.Minute)
	c.expect(
		msg("a: 🔴 b：失联", "只有 a 一个视角"),
		msg("b: 🔴 a：失联", "只有 b 一个视角"))
}

func TestAllPeersDownAddsWarning(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	c.run(5 * time.Minute)
	c.nodes["b"].on, c.nodes["c"].on = false, false
	c.run(10 * time.Minute)
	c.expect(msg("🔴 b：失联", "🔴 c：失联", "先别急着重启"))
}

// 主节点卡住几分钟又恢复，不能把“这段时间没收到消息”当成别人挂了。
func TestFrozenMainBlamesNobody(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	c.run(5 * time.Minute)
	c.nodes["a"].frozen, c.nodes["a"].fail = true, wire.Hung
	c.run(5 * time.Minute)
	c.expect(msg("b: 🔴 a：疑似假死"))
	c.nodes["a"].frozen = false
	for _, l := range []string{"a>b", "a>c", "b>a", "c>a"} {
		c.cut[l] = true // 刚醒来的第一轮心跳还没有结果
	}
	c.run(10 * time.Second)
	c.expect()
	clear(c.cut)
	c.run(5 * time.Minute)
	c.expect(msg("b: 🟢 a：已恢复"))
}

func TestTelegramBlockedOnMain(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	c.nodes["a"].tg = false
	c.run(5 * time.Minute)
	c.nodes["c"].on = false
	c.run(5 * time.Minute)
	c.expect(msg("b: 🔴 c：失联", "主节点 a 暂时发不了 Telegram"))
}

func TestTakeoverDoesNotRepeatKnownProblems(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	c.run(5 * time.Minute)
	c.nodes["c"].found = []finding{{key: "disk /", title: "磁盘快满了", after: 3 * time.Minute}}
	c.run(2 * time.Minute)
	c.expect()
	c.run(5 * time.Minute)
	c.expect(msg("a: 🔴 c：磁盘快满了"))
	c.nodes["a"].on = false
	c.run(5 * time.Minute)
	c.expect(msg("b: 🔴 a：失联"))
	c.nodes["c"].found = nil
	c.run(5 * time.Minute)
	c.expect(msg("b: 🟢 c：已恢复，之前是“磁盘快满了”"))
}

// 机器失联后，它之前的磁盘告警不能算恢复。
func TestProblemsOfDownNodeAreHeld(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	c.nodes["c"].found = []finding{{key: "swap", title: "Swap", after: time.Minute}}
	c.run(5 * time.Minute)
	c.expect(msg("🔴 c：Swap"))
	c.nodes["c"].on = false
	c.run(10 * time.Minute)
	c.expect(msg("🔴 c：失联"))
}

func TestFlappingDoesNotSpam(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	c.run(5 * time.Minute)
	for range 10 { // 每 2 分钟才应答一次
		c.nodes["c"].on = false
		c.run(110 * time.Second)
		c.nodes["c"].on = true
		c.run(10 * time.Second)
	}
	if len(c.sent) > 3 {
		t.Errorf("20 分钟内发了 %d 条：\n%s", len(c.sent), strings.Join(c.sent, "\n---\n"))
	}
}

func TestQuietProblemHasNoRecovery(t *testing.T) {
	c := newCluster(t, "a", "b")
	c.run(2 * time.Minute)
	c.nodes["b"].found = []finding{{key: "rebooted", title: "刚重启过", quiet: true}}
	c.run(10 * time.Minute)
	c.expect(msg("a: 🔴 b：刚重启过"))
	c.nodes["b"].found = nil
	c.run(10 * time.Minute)
	c.expect()
}

func TestDailyReportOnce(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	c.now = time.Date(2026, 12, 31, 0, 50, 0, 0, time.UTC) // 北京时间 08:50
	for _, n := range c.names {
		c.reboot(n)
	}
	c.run(11 * time.Minute)
	c.expect(msg("a: 📋 日报：3 台中 3 台在线", "✅ c：可用内存 50M/950M"))
	c.nodes["a"].on = false // 发完就挂，接管的不能再发一遍
	c.run(30 * time.Minute)
	c.expect(msg("b: 🔴 a：失联"))
}

// 本机一轮检查拖得太久时，没真正探测失败过就不能下结论。
func TestSilenceAloneIsNotDown(t *testing.T) {
	c := newCluster(t, "a", "b")
	c.run(5 * time.Minute)
	e := c.nodes["a"].engine
	for range 90 {
		c.now = c.now.Add(time.Second)
		e.Alive(c.now)
	}
	if m := e.Step(c.now); m != nil {
		t.Fatalf("不该告警：%s", m.Text)
	}
	e.Answered("b", nil, wire.Refused, c.now)
	if m := e.Step(c.now); m == nil || !strings.Contains(m.Text, "poke 没在运行") {
		t.Fatal("探测失败后应当告警")
	}
}

func TestReplayedHeartbeatDoesNotCount(t *testing.T) {
	c := newCluster(t, "a", "b")
	old := *c.nodes["b"].engine.Report(c.now)
	e := c.nodes["a"].engine
	e.Heard(&old, c.now)
	for range 12 {
		c.now = c.now.Add(10 * time.Second)
		replay := old
		e.Heard(&replay, c.now)
		e.Answered("b", nil, wire.Unreachable, c.now)
		e.SetSelf(netcheck.Result{NetOK: true, DNSOK: true, TelegramOK: true}, nil, nil)
		if m := e.Step(c.now); m != nil {
			if !strings.Contains(m.Text, "b：失联") {
				t.Fatalf("内容不对：%s", m.Text)
			}
			return
		}
	}
	t.Fatal("重放旧心跳骗过了失联判断")
}
