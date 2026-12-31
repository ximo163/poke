package config

import (
	"strings"
	"testing"
	"time"
)

const good = `
secret: "0123456789012345678901234567890123456789"
telegram: {token: "1:abc", chat_id: -100123}
limits: {disk_pct: 80}
timing: {interval: 20s}
nodes:
  - {name: 主, addrs: [1.2.3.4], ssh: local}
  - {name: b, addrs: [1.2.3.5, "fd7a::1"], ssh: root@1.2.3.5, limits: {swap_of_ram_pct: 0}, checks: [{name: x, tcp: "127.0.0.1:1"}]}
`

func TestForNodeRoundTrip(t *testing.T) {
	c, err := Parse([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.ForNode("b")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "root@") {
		t.Error("装到机器上的配置不该带 ssh 信息")
	}
	got, err := Parse(b)
	if err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if got.Self != "b" || got.Telegram.ChatID != "-100123" || got.Timing.Interval != 20*time.Second ||
		got.Timing.DownAfter != time.Minute || len(got.Node("b").Checks) != 1 {
		t.Errorf("往返后不一致：%s", b)
	}
	l := got.LimitsFor("b")
	if l[DiskPct] != 80 || l[SwapOfRAMPct] != 0 || l[MemAvailablePct] != 10 {
		t.Errorf("阈值合并不对：%v", l)
	}
	if c.Nodes[1].SSH == "" {
		t.Error("ForNode 不该改动原配置")
	}
}

func TestBadConfigs(t *testing.T) {
	for name, edit := range map[string][2]string{
		"域名当地址": {"1.2.3.4", "vps.example.com"},
		"拼错的键":  {"limits: {disk_pct: 80}", "limit: {disk_pct: 80}"},
		"拼错的阈值": {"disk_pct", "disk"},
		"重名":    {"name: 主", "name: b"},
		"间隔太长":  {"interval: 20s", "interval: 40s"},
		"阈值太短":  {"interval: 20s", "interval: 1s, down_after: 5s"},
		"密钥太短":  {"0123456789012345678901234567890123456789", "short"},
		"缺检查目标": {`tcp: "127.0.0.1:1"`, ""},
	} {
		if _, err := Parse([]byte(strings.Replace(good, edit[0], edit[1], 1))); err == nil {
			t.Errorf("%s：应当报错", name)
		}
	}
}

func TestTemplate(t *testing.T) {
	y := Template()
	if y == Template() {
		t.Error("每次生成的密钥应当不同")
	}
	if _, err := Parse([]byte(y)); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("没填 Telegram 应当报错，密钥则应当有效：%v", err)
	}
	y = strings.Replace(strings.Replace(y, `token: ""`, `token: "t"`, 1), `chat_id: ""`, `chat_id: "1"`, 1)
	if _, err := Parse([]byte(y)); err != nil {
		t.Errorf("填好后应当可用：%v", err)
	}
	// 注释里写的默认值要和真正的默认值一致
	var on []string
	for line := range strings.Lines(y) {
		if strings.HasPrefix(line, "# daily_report") {
			on = append(on, line[2:])
		}
	}
	i := strings.Index(y, "\n# limits:")
	for line := range strings.Lines(y[i+1:]) {
		on = append(on, line[2:])
	}
	full, err := Parse([]byte(y + strings.Join(on, "")))
	if err != nil {
		t.Fatal(err)
	}
	d := defaults()
	if full.Timing != d.Timing || full.Daily != d.Daily ||
		strings.Join(full.SelfCheck.IPs, ",") != strings.Join(d.SelfCheck.IPs, ",") ||
		strings.Join(full.SelfCheck.Domains, ",") != strings.Join(d.SelfCheck.Domains, ",") ||
		strings.Join(full.SelfCheck.DNS, ",") != strings.Join(d.SelfCheck.DNS, ",") {
		t.Error("模板注释和默认值不一致")
	}
	for k, v := range defaultLimits {
		if full.Limits[k] != v {
			t.Errorf("模板里 %s 是 %v，默认值是 %v", k, full.Limits[k], v)
		}
	}
}
