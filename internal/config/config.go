// Package config 读写 poke 的配置。部署用的 poke.yaml 和装到每台机器上的
// /etc/poke/config.yaml 是同一种格式，后者多一个 self 字段。
package config

import (
	"bytes"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"time"
	_ "time/tzdata" // 目标机可能没装时区数据

	"go.yaml.in/yaml/v3"
)

// InstalledPath 是配置在被监控机器上的位置。
const InstalledPath = "/etc/poke/config.yaml"

type Config struct {
	Self        string             `yaml:"self,omitempty"` // 本机是哪个节点，由 deploy 写入
	Secret      string             `yaml:"secret"`
	Port        int                `yaml:"port"`
	Telegram    Telegram           `yaml:"telegram"`
	WatchdogURL string             `yaml:"watchdog_url,omitempty"`
	Daily       Daily              `yaml:"daily_report"`
	Timing      Timing             `yaml:"timing"`
	SelfCheck   SelfCheck          `yaml:"self_check"`
	Limits      map[string]float64 `yaml:"limits,omitempty"`
	Nodes       []Node             `yaml:"nodes"` // 顺序就是接管顺序，第一台是主节点
}

type Telegram struct {
	Token  string `yaml:"token"`
	ChatID string `yaml:"chat_id"`
	API    string `yaml:"api"`
}

type Daily struct {
	At       string `yaml:"at"` // "09:00"；"off" 关闭
	Timezone string `yaml:"timezone"`
}

type Timing struct {
	Interval    time.Duration `yaml:"interval"`     // 心跳和自检间隔
	DownAfter   time.Duration `yaml:"down_after"`   // 多久没消息算失联
	LinkAfter   time.Duration `yaml:"link_after"`   // 只有部分节点连不上，持续多久才提醒
	ClearAfter  time.Duration `yaml:"clear_after"`  // 恢复要稳定多久才报
	RemindEvery time.Duration `yaml:"remind_every"` // 没恢复时多久再提醒一次，之后每次间隔加倍
	RemindMax   time.Duration `yaml:"remind_max"`   // 提醒间隔最长拉到多久
	Sustain     time.Duration `yaml:"sustain"`      // 资源超限持续多久才报
	CheckAfter  time.Duration `yaml:"check_after"`  // DNS、Telegram、业务检查失败多久才报
	KernelHold  time.Duration `yaml:"kernel_hold"`  // 内核报错多久没再出现才算恢复
}

type SelfCheck struct {
	IPs     []string `yaml:"ips"`     // 不经过 DNS 的外网地址，ip:port
	Domains []string `yaml:"domains"` // 要经过系统 DNS 的域名
	DNS     []string `yaml:"dns"`     // 系统 DNS 坏了时改用的服务器，ip:port
}

type Node struct {
	Name   string             `yaml:"name"`
	Addrs  []string           `yaml:"addrs"`
	SSH    string             `yaml:"ssh,omitempty"` // ssh 目标；"local" 表示就是运行 deploy 的这台
	Limits map[string]float64 `yaml:"limits,omitempty"`
	Checks []Check            `yaml:"checks,omitempty"`
}

// Check 是一项业务检查，TCP 和 Container 二选一。
type Check struct {
	Name      string `yaml:"name"`
	TCP       string `yaml:"tcp,omitempty"`
	Container string `yaml:"container,omitempty"`
}

// 阈值名。值为 0 表示不检查这一项。
const (
	MemAvailablePct = "mem_available_pct"
	SwapOfRAMPct    = "swap_of_ram_pct"
	MemStallPct     = "mem_stall_pct"
	BlockedProcs    = "blocked_procs"
	LoadPerCPU      = "load_per_cpu"
	DiskPct         = "disk_pct"
	MemGrowthPct    = "mem_growth_pct"
)

var defaultLimits = map[string]float64{
	MemAvailablePct: 10,
	SwapOfRAMPct:    100,
	MemStallPct:     10,
	BlockedProcs:    5,
	LoadPerCPU:      4,
	DiskPct:         90,
	MemGrowthPct:    15,
}

func defaults() Config {
	return Config{
		Port:     19610,
		Telegram: Telegram{API: "https://api.telegram.org"},
		Daily:    Daily{At: "09:00", Timezone: "Asia/Shanghai"},
		Timing: Timing{
			Interval:    10 * time.Second,
			DownAfter:   time.Minute,
			LinkAfter:   3 * time.Minute,
			ClearAfter:  time.Minute,
			RemindEvery: time.Hour,
			RemindMax:   24 * time.Hour,
			Sustain:     3 * time.Minute,
			CheckAfter:  time.Minute,
			KernelHold:  2 * time.Hour,
		},
		SelfCheck: SelfCheck{
			IPs:     []string{"1.1.1.1:443", "8.8.8.8:443", "9.9.9.9:443", "[2606:4700:4700::1111]:443"},
			Domains: []string{"www.google.com", "www.microsoft.com", "www.cloudflare.com"},
			DNS:     []string{"1.1.1.1:53", "8.8.8.8:53"},
		},
	}
}

func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

func Parse(b []byte) (*Config, error) {
	c := defaults()
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true) // 拼错的键要报出来，不能悄悄用默认值
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("配置格式不对：%w", err)
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if len(c.Secret) < 32 {
		bad("secret 至少 32 个字符，用 poke init 生成")
	}
	if c.Telegram.Token == "" || c.Telegram.ChatID == "" {
		bad("telegram.token 和 telegram.chat_id 都要填")
	}
	if c.Port < 1 || c.Port > 65535 {
		bad("port 不对：%d", c.Port)
	}
	t := c.Timing
	for name, d := range map[string]time.Duration{
		"interval": t.Interval, "down_after": t.DownAfter, "link_after": t.LinkAfter,
		"clear_after": t.ClearAfter, "remind_every": t.RemindEvery, "remind_max": t.RemindMax, "sustain": t.Sustain,
		"check_after": t.CheckAfter, "kernel_hold": t.KernelHold,
	} {
		if d < time.Second {
			bad("timing.%s 至少 1s", name)
		}
	}
	if t.DownAfter < 3*t.Interval || t.DownAfter < 30*time.Second {
		// 对方假死或自己 DNS 坏了时，一轮检查本身就要好几秒
		bad("timing.down_after 至少 30s，并且至少是 interval 的 3 倍，否则会误报")
	}
	if c.Daily.At != "off" {
		if _, err := time.Parse("15:04", c.Daily.At); err != nil {
			bad("daily_report.at 要写成 09:00 这样，或者 off")
		}
	}
	if _, err := time.LoadLocation(c.Daily.Timezone); err != nil {
		bad("daily_report.timezone 不认识：%s", c.Daily.Timezone)
	}
	for _, a := range append(append([]string{}, c.SelfCheck.IPs...), c.SelfCheck.DNS...) {
		if _, err := netip.ParseAddrPort(a); err != nil {
			bad("self_check 里的 %q 要写成 IP:端口", a)
		}
	}
	if len(c.SelfCheck.IPs) == 0 || len(c.SelfCheck.Domains) == 0 {
		bad("self_check.ips 和 self_check.domains 都不能为空")
	}
	checkLimits := func(where string, m map[string]float64) {
		for k := range m {
			if _, ok := defaultLimits[k]; !ok {
				bad("%s 里没有 %q 这个阈值", where, k)
			}
		}
	}
	checkLimits("limits", c.Limits)

	if len(c.Nodes) == 0 {
		bad("nodes 是空的")
	}
	seen := map[string]bool{}
	for _, n := range c.Nodes {
		if n.Name == "" || strings.Contains(n.Name, "/") {
			bad("节点名不能为空，也不能含 /：%q", n.Name)
		}
		if seen[n.Name] {
			bad("节点名重复：%s", n.Name)
		}
		seen[n.Name] = true
		if len(n.Addrs) == 0 {
			bad("节点 %s 没写 addrs", n.Name)
		}
		for _, a := range n.Addrs {
			if _, err := netip.ParseAddr(a); err != nil {
				bad("节点 %s 的地址 %q 必须是 IP：心跳不能依赖可能坏掉的 DNS", n.Name, a)
			}
		}
		if strings.HasPrefix(n.SSH, "-") {
			bad("节点 %s 的 ssh 不能以 - 开头", n.Name)
		}
		checkLimits("节点 "+n.Name+" 的 limits", n.Limits)
		for _, k := range n.Checks {
			if k.Name == "" || (k.TCP == "") == (k.Container == "") {
				bad("节点 %s 的每项 checks 都要有 name，并且 tcp、container 二选一", n.Name)
			}
		}
	}
	if c.Self != "" && !seen[c.Self] {
		bad("self %q 不在 nodes 里", c.Self)
	}
	return errors.Join(errs...)
}

// Node 按名字找节点，找不到返回 nil。
func (c *Config) Node(name string) *Node {
	for i := range c.Nodes {
		if c.Nodes[i].Name == name {
			return &c.Nodes[i]
		}
	}
	return nil
}

// LimitsFor 返回某节点实际生效的阈值：默认值 < 全局 < 节点自己的。
func (c *Config) LimitsFor(name string) map[string]float64 {
	out := map[string]float64{}
	for _, m := range []map[string]float64{defaultLimits, c.Limits, c.Node(name).Limits} {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// ForNode 生成装到某台机器上的配置。不带 ssh 信息，被监控的机器用不着。
func (c *Config) ForNode(name string) ([]byte, error) {
	out := *c
	out.Self = name
	out.Nodes = append([]Node{}, c.Nodes...)
	for i := range out.Nodes {
		out.Nodes[i].SSH = ""
	}
	return yaml.Marshal(out)
}

//go:embed template.yaml
var template string

// Template 返回带新密钥的配置模板。
func Template() string {
	b := make([]byte, 32)
	rand.Read(b)
	return strings.Replace(template, "@SECRET@", hex.EncodeToString(b), 1)
}
