package agent

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ximo163/poke/internal/config"
	"github.com/ximo163/poke/internal/metrics"
	"github.com/ximo163/poke/internal/netcheck"
	"github.com/ximo163/poke/internal/wire"
)

const (
	maxClockSkew  = 2 * time.Minute
	notifyBackoff = time.Minute // 发送失败后先让别的节点来发
	worseBy       = 1.5         // 比上次告警时严重这么多倍就再报一次
	dailyWindow   = 10 * time.Minute
	stallGap      = 15 * time.Second // 每秒一次的 Alive 隔了这么久，说明本机卡住过
)

// Engine 决定谁挂了、由谁汇报、发什么。它不碰网络，也不读时钟，
// 时间都由调用方传入，所以可以用虚拟时钟模拟整个集群。
type Engine struct {
	mu   sync.Mutex
	cfg  *config.Config
	self string
	loc  *time.Location

	net      netcheck.Result
	sample   *metrics.Sample
	problems []wire.Problem

	peers     map[string]*peer
	baseline  time.Time // 从这时起本机一直在运行并且能上网
	lastAlive time.Time
	linkSince map[string]time.Time
	announced map[string]*announcement // 由本机负责提醒和报恢复的问题
	sendFail  time.Time
	dailySent string
}

type peer struct {
	report    *wire.Report
	seen      time.Time
	requestMs int64 // 对方上一次心跳请求的时间戳，防重放
	failure   wire.Failure
	misses    int // 连续几次没有应答
	history   history
}

type announcement struct {
	problem  wire.Problem
	lastSent time.Time
	told     float64   // 上次告诉用户时的严重程度
	reminds  int       // 自上次变严重以来提醒过几次
	clearing time.Time // 从何时起不再异常
}

func NewEngine(cfg *config.Config, now time.Time) *Engine {
	loc, err := time.LoadLocation(cfg.Daily.Timezone)
	if err != nil {
		loc = time.UTC // validate 已检查过
	}
	e := &Engine{cfg: cfg, self: cfg.Self, loc: loc, baseline: now, lastAlive: now,
		peers: map[string]*peer{}, linkSince: map[string]time.Time{}, announced: map[string]*announcement{}}
	for _, n := range cfg.Nodes {
		if n.Name != e.self {
			e.peers[n.Name] = &peer{failure: wire.Unreachable}
		}
	}
	return e
}

// SetSelf 更新本机的自检结果和问题。
func (e *Engine) SetSelf(net netcheck.Result, sample *metrics.Sample, problems []wire.Problem) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.net, e.sample, e.problems = net, sample, problems
}

// Heard 处理对方主动发来的心跳。
func (e *Engine) Heard(r *wire.Report, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.peers[r.From]
	skew := now.Sub(time.UnixMilli(r.SentMs)).Abs()
	if p == nil || skew > maxClockSkew || r.SentMs <= p.requestMs {
		return // 不认识，或者是旧消息重放。时钟偏差大的节点仍可通过 Answered 证明自己活着
	}
	p.requestMs = r.SentMs
	p.heard(r, now)
}

// Answered 处理本机去问对方的结果。
func (e *Engine) Answered(name string, r *wire.Report, failure wire.Failure, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.peers[name]
	if r != nil && r.From != name {
		r, failure = nil, wire.Rejected // 两个节点的地址写反了
	}
	if r == nil {
		p.failure = failure
		p.misses++
		return
	}
	p.heard(r, now)
}

func (p *peer) heard(r *wire.Report, now time.Time) {
	p.report, p.seen, p.misses = r, now, 0
	if r.Metrics != nil {
		p.history.add(now, r.Metrics)
	}
}

// Report 是本机当前要告诉其他节点的内容。
func (e *Engine) Report(now time.Time) *wire.Report {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := &wire.Report{From: e.self, SentMs: now.UnixMilli(), NetOK: e.net.NetOK, CanNotify: e.canNotify(now),
		Metrics: e.sample, Problems: e.problems, Views: map[string]wire.View{}, DailySent: e.dailySent}
	for name, p := range e.peers {
		r.Views[name] = wire.View{Status: e.status(p, now), CanNotify: p.report != nil && p.report.CanNotify}
	}
	for _, id := range sortedKeys(e.announced) {
		r.Announced = append(r.Announced, e.announced[id].problem)
	}
	return r
}

func (e *Engine) canNotify(now time.Time) bool {
	return e.net.NetOK && e.net.TelegramOK && now.Sub(e.sendFail) > notifyBackoff
}

// status 是本机单方面对某节点的看法。
func (e *Engine) status(p *peer, now time.Time) wire.Status {
	limit := e.cfg.Timing.DownAfter
	switch {
	case now.Sub(p.seen) <= limit:
		return wire.Up
	case now.Sub(e.baseline) <= limit:
		return wire.Unknown // 没消息可能是因为本机自己刚才断网或没在运行
	case p.misses == 0:
		return wire.Unknown // 从上次有消息到现在还没探测失败过，不能凭空说它挂了
	default:
		return wire.Down
	}
}

// verdict 综合所有还能上网的节点的看法。
type verdict struct {
	status  wire.Status
	cannot  []string // 连不上它的节点
	can     []string // 连得上它的节点
	partial bool     // 有的连得上，有的连不上
}

func (e *Engine) judge(name string, now time.Time) verdict {
	var v verdict
	count := func(observer string, s wire.Status) {
		switch s {
		case wire.Up:
			v.can = append(v.can, observer)
		case wire.Down:
			v.cannot = append(v.cannot, observer)
		}
	}
	mine := e.status(e.peers[name], now)
	count(e.self, mine)
	for _, n := range e.cfg.Nodes {
		p := e.peers[n.Name]
		if p == nil || n.Name == name || e.status(p, now) != wire.Up || !p.report.NetOK {
			continue // 自己都上不了网的节点，它的看法不算数
		}
		count(n.Name, p.report.Views[name].Status)
	}
	switch {
	case len(v.can) > 0:
		v.status = wire.Up
		v.partial = len(v.cannot) > 0
	case mine == wire.Down:
		v.status = wire.Down
	default:
		v.status = wire.Unknown
	}
	return v
}

// leader 是当前负责汇报的节点：按配置顺序，第一个活着并且能发 Telegram 的。
func (e *Engine) leader(now time.Time) string {
	for _, n := range e.cfg.Nodes {
		if n.Name == e.self {
			if e.canNotify(now) {
				return e.self
			}
			continue
		}
		p := e.peers[n.Name]
		switch e.status(p, now) {
		case wire.Up:
			if p.report.CanNotify {
				return n.Name
			}
			continue
		case wire.Unknown:
			return n.Name // 先等它，不抢
		}
		for _, q := range e.peers { // 本机连不上它，但别人连得上，就还是由它汇报
			if e.status(q, now) == wire.Up {
				if v := q.report.Views[n.Name]; v.Status == wire.Up && v.CanNotify {
					return n.Name
				}
			}
		}
	}
	return ""
}

// Leader 返回当前负责汇报的节点名，没有则为空。
func (e *Engine) Leader(now time.Time) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.leader(now)
}

// Alive 要每秒调用一次，用来发现本机自己卡住过（机器假死、虚拟机被暂停）。
func (e *Engine) Alive(now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.alive(now)
}

func (e *Engine) alive(now time.Time) {
	if now.Sub(e.lastAlive) > stallGap {
		e.baseline = now // 卡住期间没收到消息，不能怪别人
	}
	e.lastAlive = now
}

// Message 是要发到 Telegram 的一条消息。发完必须调用 Done。
type Message struct {
	Text string
	done func(ok bool, now time.Time)
}

// Done 记录发送结果。失败的内容下次会重新生成。
func (m *Message) Done(ok bool, now time.Time) { m.done(ok, now) }

// Step 每个周期调用一次，在自检和心跳都做完之后。没有要发的就返回 nil。
func (e *Engine) Step(now time.Time) *Message {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.alive(now)
	if !e.net.NetOK {
		e.baseline = now // 自己断网，这段时间没收到消息不能怪别人
		return nil
	}

	active, held := e.active(now)
	if !e.canNotify(now) {
		return nil
	}
	leading := e.leader(now) == e.self
	if leading {
		e.adopt(now)
	}

	var opens, worse, reminds, closes []string // 问题 ID
	if leading {
		handled := map[string]bool{}
		for _, p := range e.peers {
			if p.report != nil {
				for _, a := range p.report.Announced {
					handled[a.ID()] = true
				}
			}
		}
		for _, id := range sortedKeys(active) {
			if e.announced[id] == nil && !handled[id] {
				opens = append(opens, id)
			}
		}
	}
	for _, id := range sortedKeys(e.announced) {
		if e.takenBack(id, now) {
			delete(e.announced, id)
			continue
		}
		a := e.announced[id]
		p, on := active[id]
		switch {
		case on:
			a.problem, a.clearing = p, time.Time{}
			quietFor := now.Sub(a.lastSent)
			switch {
			case p.Quiet:
			case p.Value >= a.told*worseBy && a.told > 0 && quietFor >= e.cfg.Timing.CheckAfter:
				worse = append(worse, id)
			case quietFor >= e.remindGap(a.reminds):
				reminds = append(reminds, id)
			}
		case held(a.problem):
		case a.problem.Key == "down" && e.stuttering(a.problem.Node, now):
			a.clearing = time.Time{} // 要连续应答才算恢复，否则时好时坏的机器会刷屏
		case a.clearing.IsZero():
			a.clearing = now
		case now.Sub(a.clearing) < e.cfg.Timing.ClearAfter:
		case a.problem.Quiet:
			delete(e.announced, id)
		default:
			closes = append(closes, id)
		}
	}

	var parts []string
	for _, id := range opens {
		parts = append(parts, "🔴 "+describe(active[id]))
	}
	if n := e.allPeersDown(opens, active); n > 1 {
		parts = append(parts, "⚠️ 其他节点同时全部失联，而本机上网正常。更可能是本机到它们的线路或防火墙有问题，先别急着重启它们")
	}
	for _, id := range worse {
		parts = append(parts, "📈 更严重了："+describe(active[id]))
	}
	for _, id := range reminds {
		p := active[id]
		parts = append(parts, "🔁 还没恢复（"+span(now.Sub(time.Unix(p.Since, 0)))+"）："+describe(p))
	}
	for _, id := range closes {
		p := e.announced[id].problem
		parts = append(parts, fmt.Sprintf("🟢 %s：已恢复，之前是“%s”，持续 %s", p.Node, p.Title,
			span(e.announced[id].clearing.Sub(time.Unix(p.Since, 0)))))
	}
	today := e.dailyDue(now)
	if today != "" && leading {
		parts = append(parts, e.summary(now, active))
	} else {
		today = ""
	}
	if len(parts) == 0 {
		return nil
	}
	return &Message{
		Text: strings.Join(parts, "\n\n") + "\n\n— " + e.signature(now, leading),
		done: func(ok bool, now time.Time) {
			e.mu.Lock()
			defer e.mu.Unlock()
			if !ok {
				e.sendFail = now
				return
			}
			for _, id := range opens {
				e.announced[id] = &announcement{problem: active[id], lastSent: now, told: active[id].Value}
			}
			for _, id := range worse {
				a := e.announced[id]
				a.lastSent, a.told, a.reminds = now, active[id].Value, 0
			}
			for _, id := range reminds {
				e.announced[id].lastSent = now
				e.announced[id].reminds++
			}
			for _, id := range closes {
				delete(e.announced, id)
			}
			if today != "" {
				e.dailySent = today
			}
		},
	}
}

// remindGap 每提醒一次间隔加倍。一直发同样的消息只会让人静音，错过真正恶化的那条。
func (e *Engine) remindGap(reminds int) time.Duration {
	gap, most := e.cfg.Timing.RemindEvery, e.cfg.Timing.RemindMax
	for ; reminds > 0 && gap < most; reminds-- {
		gap *= 2
	}
	return min(gap, most)
}

// active 列出整个集群当前的问题。held 说明某个问题现在无从判断（比如机器已经失联），
// 既不能算还在，也不能算恢复。
func (e *Engine) active(now time.Time) (map[string]wire.Problem, func(wire.Problem) bool) {
	active := map[string]wire.Problem{}
	add := func(p wire.Problem) { active[p.ID()] = p }
	verdicts := map[string]verdict{}

	for _, p := range e.problems {
		add(p)
	}
	for _, n := range e.cfg.Nodes {
		p := e.peers[n.Name]
		if p == nil {
			continue
		}
		v := e.judge(n.Name, now)
		verdicts[n.Name] = v
		if v.status == wire.Down {
			add(e.downProblem(n.Name, p, v, now))
		}
		if v.partial {
			if e.linkSince[n.Name].IsZero() {
				e.linkSince[n.Name] = now
			}
			if since := e.linkSince[n.Name]; now.Sub(since) >= e.cfg.Timing.LinkAfter {
				add(wire.Problem{Node: n.Name, Key: "link", Title: "部分节点连不上它", Since: since.Unix(),
					Detail: fmt.Sprintf("%s 连不上，但 %s 连得上：机器没挂，是线路或防火墙的问题",
						strings.Join(v.cannot, "、"), strings.Join(v.can, "、"))})
			}
		} else if v.status == wire.Up {
			delete(e.linkSince, n.Name)
		}
		if e.status(p, now) == wire.Up {
			for _, q := range p.report.Problems {
				q.Node = n.Name
				add(q)
			}
		}
	}

	held := func(p wire.Problem) bool {
		if p.Node == e.self {
			return false
		}
		switch p.Key {
		case "down":
			return verdicts[p.Node].status == wire.Unknown
		case "link":
			return verdicts[p.Node].status != wire.Up
		default:
			return e.peers[p.Node] != nil && e.status(e.peers[p.Node], now) != wire.Up
		}
	}
	return active, held
}

func (e *Engine) downProblem(name string, p *peer, v verdict, now time.Time) wire.Problem {
	since := p.seen
	if since.IsZero() {
		since = e.baseline
	}
	out := wire.Problem{Node: name, Key: "down", Title: "失联", Since: since.Unix()}
	var d []string
	switch p.failure {
	case wire.Hung:
		out.Title = "疑似假死"
		d = append(d, "能建立连接，但程序不回应：系统内核还活着，进程卡住了")
	case wire.Refused:
		out.Title = "poke 没在运行"
		d = append(d, "机器有响应，但端口没人监听：poke 停了，或者端口被防火墙拒绝")
	case wire.Rejected:
		out.Title = "回应不对"
		d = append(d, "端口有回应，但密钥或节点名对不上：配置可能没同步，重新 poke deploy")
	default:
		d = append(d, "连接超时，整机没有响应")
	}
	if len(v.cannot) == 1 {
		if p.failure == wire.Unreachable {
			d = append(d, fmt.Sprintf("只有 %s 一个视角，也可能只是两台之间线路不通", v.cannot[0]))
		}
	} else {
		d = append(d, fmt.Sprintf("%d 个节点都连不上它：%s", len(v.cannot), strings.Join(v.cannot, "、")))
	}
	d = append(d, "本机上网正常，能访问："+strings.Join(e.net.Reached, "、"))
	if p.report != nil && p.report.Metrics != nil {
		d = append(d, fmt.Sprintf("失联前的数据（%s前）：%s", span(now.Sub(p.seen)), brief(p.report.Metrics)))
		if h := p.history.lastHour(); h != "" {
			d = append(d, h)
		}
		var open []string
		for _, q := range p.report.Problems {
			open = append(open, q.Title)
		}
		if len(open) > 0 {
			d = append(d, "当时还没解决的问题："+strings.Join(open, "；"))
		}
	}
	out.Detail = strings.Join(d, "\n")
	return out
}

// allPeersDown 在本次新报的、完全没有响应的刚好是全部其他节点时返回它们的数量，否则返回 0。
func (e *Engine) allPeersDown(opens []string, active map[string]wire.Problem) int {
	n := 0
	for _, id := range opens {
		if p := active[id]; p.Key == "down" && e.peers[p.Node].failure == wire.Unreachable {
			n++
		}
	}
	if n != len(e.peers) {
		return 0
	}
	return n
}

// adopt 接手已失联节点报过的问题，以后由本机提醒和报恢复，避免重复告警。
func (e *Engine) adopt(now time.Time) {
	for _, name := range sortedKeys(e.peers) {
		p := e.peers[name]
		if p.report == nil || len(p.report.Announced) == 0 || e.judge(name, now).status != wire.Down {
			continue
		}
		for _, a := range p.report.Announced {
			if e.announced[a.ID()] == nil {
				e.announced[a.ID()] = &announcement{problem: a, lastSent: now, told: a.Value}
			}
		}
		p.report.Announced = nil
	}
}

// stuttering 说明某节点还算在线，但最近几次心跳都没有应答。
func (e *Engine) stuttering(name string, now time.Time) bool {
	p := e.peers[name]
	return p != nil && e.status(p, now) == wire.Up && p.misses >= 3
}

// takenBack 说明排在前面的节点也在负责同一个问题（它失联期间本机接手过，现在它回来了）。
func (e *Engine) takenBack(id string, now time.Time) bool {
	for _, n := range e.cfg.Nodes {
		p := e.peers[n.Name]
		if p == nil {
			return false // 排到本机了
		}
		if e.status(p, now) == wire.Up && slices.ContainsFunc(p.report.Announced, func(a wire.Problem) bool { return a.ID() == id }) {
			return true
		}
	}
	return false
}

// dailyDue 返回该发日报的日期；不到时间或已经有人发过则返回空。
func (e *Engine) dailyDue(now time.Time) string {
	if e.cfg.Daily.At == "off" {
		return ""
	}
	at, _ := time.Parse("15:04", e.cfg.Daily.At)
	local := now.In(e.loc)
	due := time.Date(local.Year(), local.Month(), local.Day(), at.Hour(), at.Minute(), 0, 0, e.loc)
	if local.Before(due) || local.Sub(due) > dailyWindow {
		return ""
	}
	today := local.Format(time.DateOnly)
	if e.dailySent == today {
		return ""
	}
	for _, p := range e.peers {
		if p.report != nil && p.report.DailySent == today {
			return ""
		}
	}
	return today
}

func (e *Engine) summary(now time.Time, active map[string]wire.Problem) string {
	lines := []string{""}
	up := 0
	for _, n := range e.cfg.Nodes {
		m, alive := e.sample, true
		if p := e.peers[n.Name]; p != nil {
			alive = e.judge(n.Name, now).status != wire.Down
			m = nil
			if p.report != nil {
				m = p.report.Metrics
			}
		}
		switch {
		case !alive:
			lines = append(lines, "❌ "+n.Name+"：失联")
			continue
		case m == nil:
			lines = append(lines, "✅ "+n.Name)
		default:
			lines = append(lines, "✅ "+n.Name+"："+brief(m))
		}
		up++
	}
	lines[0] = fmt.Sprintf("📋 日报：%d 台中 %d 台在线", len(e.cfg.Nodes), up)
	var open []string
	for _, id := range sortedKeys(active) {
		open = append(open, "· "+active[id].Node+"："+active[id].Title)
	}
	if len(open) > 0 {
		lines = append(lines, "未恢复的问题：")
		lines = append(lines, open...)
	}
	return strings.Join(lines, "\n")
}

func (e *Engine) signature(now time.Time, leading bool) string {
	first := e.cfg.Nodes[0].Name
	if !leading || first == e.self {
		return e.self + " 汇报"
	}
	why := "暂时发不了 Telegram"
	if e.judge(first, now).status == wire.Down {
		why = "失联"
	}
	return fmt.Sprintf("%s 汇报（主节点 %s %s，临时接管）", e.self, first, why)
}

func describe(p wire.Problem) string {
	s := p.Node + "：" + p.Title
	if p.Detail != "" {
		s += "\n" + p.Detail
	}
	return s
}

func brief(m *metrics.Sample) string {
	s := fmt.Sprintf("可用内存 %s/%s，Swap 已用 %s，负载 %.1f/%d 核", size(m.MemAvailable), size(m.MemTotal), size(m.SwapUsed), m.Load1, m.CPUs)
	if len(m.Disks) > 0 {
		d := slices.MaxFunc(m.Disks, func(a, b metrics.Disk) int { return int(a.UsedPct) - int(b.UsedPct) })
		s += fmt.Sprintf("，磁盘 %s %.0f%%", d.Mount, d.UsedPct)
	}
	if m.Blocked > 0 {
		s += fmt.Sprintf("，%d 个进程卡在磁盘读写", m.Blocked)
	}
	return s + "，已开机 " + span(time.Duration(m.UptimeSec)*time.Second)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
