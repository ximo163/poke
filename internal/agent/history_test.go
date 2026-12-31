package agent

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ximo163/poke/internal/metrics"
)

const mb = 1 << 20

func users(pairs ...any) []metrics.Usage {
	var out []metrics.Usage
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, metrics.Usage{Name: pairs[i].(string), Bytes: uint64(pairs[i+1].(int)) * mb})
	}
	return out
}

// 每 10 分钟记一次，usedMB 给出第 h 小时要用多少内存。
func fill(h *history, start time.Time, hours int, usedMB func(h int) int, who func(h int) []metrics.Usage) time.Time {
	now := start
	for i := range hours * 6 {
		s := &metrics.Sample{MemTotal: 950 * mb, MemAvailable: 100 * mb}
		s.SwapUsed = uint64(usedMB(i/6)-850) * mb
		s.Users = who(i / 6)
		h.add(now, s)
		now = now.Add(10 * time.Minute)
	}
	return now.Add(-10 * time.Minute)
}

func TestTrend(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	leak := func(h int) []metrics.Usage { return users("bot-a", 300, "bot-b", 100+2*h) }

	var h history // 每小时多用 2M，一天才 48M，单看哪一刻都不起眼
	now := fill(&h, start, 24*5, func(h int) int { return 860 + 2*h }, leak)
	f := h.trend(now, 950*mb, 15)
	if len(f) != 1 || !strings.Contains(f[0].detail, "3 天前") || !strings.Contains(f[0].detail, "涨得最多：bot-b") {
		t.Fatalf("缓慢增长应当被发现：%+v", f)
	}
	if len(h.trend(now, 950*mb, 0)) != 0 {
		t.Error("写 0 应当关闭")
	}

	h = history{}
	now = fill(&h, start, 24*10, func(h int) int { return 900 + 300*((h%24)/12) }, leak)
	if f := h.trend(now, 950*mb, 15); len(f) != 0 {
		t.Errorf("每天固定时段的起伏不是增长：%+v", f)
	}

	h = history{}
	now = fill(&h, start, 24*2, func(h int) int { return 860 + 10*h }, leak)
	if f := h.trend(now, 950*mb, 15); len(f) != 0 {
		t.Errorf("数据不到三天不下结论：%+v", f)
	}
	if n := len(h.minutes); n > keepMinutes {
		t.Errorf("分钟记录没有清理：%d", n)
	}
}

func TestTopUsersComparesWithYesterday(t *testing.T) {
	var h history
	now := fill(&h, time.Unix(1_700_000_000, 0), 30, func(int) int { return 900 },
		func(h int) []metrics.Usage { return users("bot", 100+10*h, "tailscaled", 40) })
	got := h.topUsers(now)
	if !strings.Contains(got, "bot 390M，一天前 1") || !strings.Contains(got, "tailscaled 40M，一天前 40M") {
		t.Error(got)
	}
}

func TestGrowth(t *testing.T) {
	before := users("a", 300, "b", 100, "c", 50)
	for want, after := range map[string][]metrics.Usage{
		"b，100M → 250M":   users("a", 310, "b", 250),
		"d，新冒出来的，已占 400M": users("d", 400, "a", 300),
		"":                users("a", 310, "b", 105),
	} {
		if got := growth(before, after); got != want {
			t.Errorf("得到 %q，应为 %q", got, want)
		}
	}
}

func TestWorseIsReportedAgain(t *testing.T) {
	c := newCluster(t, "a", "b")
	c.run(2 * time.Minute)
	swap := func(v float64) { c.nodes["b"].found = []finding{{key: "swap", title: "Swap", value: v}} }
	swap(100)
	c.run(10 * time.Minute)
	c.expect(msg("🔴 b：Swap"))
	swap(140)
	c.run(10 * time.Minute)
	c.expect()
	swap(160)
	c.run(10 * time.Minute)
	c.expect(msg("📈 更严重了：b：Swap"))
	swap(100) // 回落再涨回来不算更严重
	c.run(5 * time.Minute)
	swap(160)
	c.run(5 * time.Minute)
	c.expect()
}

func TestRemindersBackOff(t *testing.T) {
	c := newCluster(t, "a")
	c.nodes["a"].cfg.Daily.At = "off"
	c.nodes["a"].found = []finding{{key: "swap", title: "Swap", value: 100}}
	c.run(10 * 24 * time.Hour)
	// 间隔 1、2、4、8、16 小时，之后每天一次：第一天 4 条，十天共 13 条，再加最初那条
	if n := len(c.sent); n != 14 {
		t.Errorf("十天发了 %d 条", n)
	}
}

// 用事故当时的内核日志回放：平稳期不刷屏，零点恶化要立刻说，最后要还原经过。
func TestIncidentReplay(t *testing.T) {
	f, err := os.Open("testdata/incident.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	type event struct {
		at   time.Time
		line string
	}
	var events []event
	for sc := bufio.NewScanner(f); sc.Scan(); {
		var d int
		var clock, proc string
		if n, _ := fmt.Sscanf(sc.Text(), "%d %s %s", &d, &clock, &proc); n != 3 {
			continue
		}
		at, err := time.Parse("2006-01-02 15:04:05", fmt.Sprintf("2026-12-%d %s", d, clock))
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, event{at, proc + ": page allocation failure: order:0, mode:0x820(GFP_ATOMIC)"})
	}
	if len(events) != 80 {
		t.Fatalf("读到 %d 条", len(events))
	}

	c := newCluster(t, "a", "b", "vultr")
	c.now = events[0].at.Add(-5 * time.Minute).Truncate(10 * time.Second)
	for _, n := range c.names {
		c.nodes[n].cfg.Daily.At = "off"
		c.reboot(n)
	}
	var k kernelLog
	v := c.nodes["vultr"]
	step := func() {
		for len(events) > 0 && !events[0].at.After(c.now) {
			k.add(events[0].line, events[0].at)
			events = events[1:]
		}
		v.found = k.findings(c.now, v.cfg.Timing.KernelHold)
		c.run(10 * time.Second)
	}
	until := func(clock string) {
		end, _ := time.Parse("2006-01-02 15:04", "2026-12-"+clock)
		for c.now.Before(end) {
			step()
		}
	}
	until("30 13:51")
	c.expect(msg("a: 🔴 vultr：内核报错：申请不到内存"))
	until("31 00:00")
	for _, s := range c.sent {
		if !strings.Contains(s, "🔁") {
			t.Errorf("平稳期只该有提醒：%s", s)
		}
	}
	if len(c.sent) > 3 {
		t.Errorf("平稳的十小时里提醒了 %d 次", len(c.sent))
	}
	c.sent = nil
	until("31 00:06")
	c.expect(msg("a: 📈 更严重了：vultr：内核报错：申请不到内存", "最近一小时 15 次"))
	until("31 03:06")
	c.sent = nil
	v.on = false
	c.run(3 * time.Minute)
	c.expect(msg("a: 🔴 vultr：失联", "失联前的经过", "· 1 小时 0 分钟前：可用内存 50M", "· 最后：", "当时还没解决的问题：内核报错：申请不到内存"))
}
