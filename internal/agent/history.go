package agent

import (
	"fmt"
	"slices"
	"time"

	"github.com/ximo163/poke/internal/metrics"
)

const (
	keepMinutes = 61
	keepHours   = 60 * 24
	day         = 24 * time.Hour
)

// history 是一台机器的内存变化。只放在内存里：机器快不行时最不该做的就是写盘，
// 而且它死后要靠别的机器手里的这一份来还原经过。
type history struct {
	minutes []point // 最近一小时，每分钟一条
	hours   []hour  // 最近 60 天，每小时一条
}

type point struct {
	at     time.Time
	sample *metrics.Sample
}

type hour struct {
	at    time.Time
	need  float64 // 这一小时平均要用多少内存，含 Swap
	n     int
	users []metrics.Usage
}

// need 是实际需要的内存：物理内存里用掉的，加上被挤到 Swap 里的。
func need(s *metrics.Sample) uint64 { return s.MemTotal - s.MemAvailable + s.SwapUsed }

func (h *history) add(now time.Time, s *metrics.Sample) {
	if n := len(h.minutes); n > 0 && now.Sub(h.minutes[n-1].at) < time.Minute {
		h.minutes[n-1].sample = s // 时间不变，这样每分钟仍会新开一条
	} else {
		h.minutes = append(h.minutes, point{now, s})
		h.minutes = h.minutes[max(0, len(h.minutes)-keepMinutes):]
	}
	if n := len(h.hours); n == 0 || now.Sub(h.hours[n-1].at) >= time.Hour {
		h.hours = append(h.hours, hour{at: now})
		h.hours = h.hours[max(0, len(h.hours)-keepHours):]
	}
	last := &h.hours[len(h.hours)-1]
	last.n++
	last.need += (float64(need(s)) - last.need) / float64(last.n)
	last.users = s.Users
}

// dayBefore 是截至 end 的 24 小时里平均要用的内存；数据不足半天时 ok 为 false。
func (h *history) dayBefore(end time.Time) (avg float64, ok bool) {
	n := 0
	for _, p := range h.hours {
		if p.at.After(end.Add(-day)) && !p.at.After(end) {
			avg += p.need
			n++
		}
	}
	return avg / float64(max(n, 1)), n >= 12
}

func (h *history) usersAt(t time.Time) []metrics.Usage {
	for _, p := range h.hours {
		if d := t.Sub(p.at); d >= 0 && d < time.Hour {
			return p.users
		}
	}
	return nil
}

// trend 找出缓慢但持续的内存增长。用整天的平均值比较，每天固定时段的起伏不会误报。
func (h *history) trend(now time.Time, total uint64, limitPct float64) []finding {
	recent, ok := h.dayBefore(now)
	if limitPct <= 0 || !ok || recent < 0.7*float64(total) {
		return nil // 内存还很宽裕，涨一点不用管
	}
	for _, days := range []int{3, 7, 30} {
		ago := time.Duration(days) * day
		old, ok1 := h.dayBefore(now.Add(-ago))
		mid, ok2 := h.dayBefore(now.Add(-ago / 2))
		grown := recent - old
		if !ok1 || !ok2 || old > mid || mid > recent || grown < limitPct/100*float64(total) {
			continue
		}
		detail := fmt.Sprintf("%d 天前平均要用 %s，最近一天平均 %s，物理内存共 %s。",
			days, size(uint64(old)), size(uint64(recent)), size(total))
		if left := float64(total) - recent; left > 0 {
			detail += fmt.Sprintf("照这个速度，约 %.0f 天后物理内存就不够用了", max(1, left/grown*float64(days)))
		} else {
			detail += "已经超过物理内存，多出来的都在 Swap 里"
		}
		if up := growth(h.usersAt(now.Add(-ago)), h.usersAt(now)); up != "" {
			detail += "\n涨得最多：" + up
		}
		return []finding{{key: "trend", title: "内存占用在一天天变大", detail: detail, value: grown}}
	}
	return nil
}

// topUsers 列出现在占内存最多的，并和一天前比较。
func (h *history) topUsers(now time.Time) string {
	if len(h.minutes) == 0 {
		return ""
	}
	users := h.minutes[len(h.minutes)-1].sample.Users
	if len(users) == 0 {
		return ""
	}
	old := h.usersAt(now.Add(-day))
	out := "占内存最多（含 Swap）："
	for _, u := range users[:min(len(users), 5)] {
		out += "\n· " + label(u) + " " + size(u.Bytes)
		if was := find(old, u.Name); was > 0 {
			out += "，一天前 " + size(was)
		}
	}
	return out
}

// lastHour 还原最后一小时的经过。
func (h *history) lastHour() string {
	n := len(h.minutes)
	if n < 2 {
		return ""
	}
	end := h.minutes[n-1]
	out := "失联前的经过："
	shown := -1
	for _, before := range []time.Duration{60, 30, 15, 5, 2, 0} {
		i := slices.IndexFunc(h.minutes, func(p point) bool { return end.at.Sub(p.at) <= before*time.Minute })
		if i == shown {
			continue
		}
		shown = i
		s := h.minutes[i].sample
		when := "最后"
		if i < n-1 {
			when = span(end.at.Sub(h.minutes[i].at)) + "前"
		}
		out += fmt.Sprintf("\n· %s：可用内存 %s，Swap %s，负载 %.1f，等内存 %.0f%%",
			when, size(s.MemAvailable), size(s.SwapUsed), s.Load1, s.MemStall)
	}
	if up := growth(h.minutes[0].sample.Users, end.sample.Users); up != "" {
		out += "\n这段时间涨得最多：" + up
	}
	if top := h.topUsers(end.at); top != "" {
		out += "\n" + top
	}
	return out
}

// growth 说明谁涨得最多。涨幅不到 20M 不值得说。
func growth(before, after []metrics.Usage) string {
	if len(before) == 0 {
		return ""
	}
	var best string
	var most uint64 = 20 << 20
	for _, u := range after {
		// 以前没进前几名的，不知道当时多少，只能按排名最后那个的占用估计上限
		was, known := find(before, u.Name), true
		if was == 0 {
			was, known = before[len(before)-1].Bytes, false
		}
		if u.Bytes < was+most {
			continue
		}
		most = u.Bytes - was
		if known {
			best = fmt.Sprintf("%s，%s → %s", label(u), size(was), size(u.Bytes))
		} else {
			best = fmt.Sprintf("%s，新冒出来的，已占 %s", label(u), size(u.Bytes))
		}
	}
	return best
}

func find(users []metrics.Usage, name string) uint64 {
	for _, u := range users {
		if u.Name == name {
			return u.Bytes
		}
	}
	return 0
}

func label(u metrics.Usage) string {
	if u.Container != "" {
		return "容器 " + u.Name
	}
	return u.Name
}

// blame 给和内存有关的问题附上占内存最多的进程。
func blame(found []finding, top string) {
	if top == "" {
		return
	}
	for i := range found {
		switch f := &found[i]; f.key {
		case "memory", "swap", "mem-stall", "blocked", "trend", "kernel-page-alloc", "kernel-hung", "kernel-oom":
			f.detail += "\n" + top
		}
	}
}
