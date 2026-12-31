package agent

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/ximo163/poke/internal/config"
	"github.com/ximo163/poke/internal/metrics"
)

func keys(found []finding) string {
	s := ""
	for _, f := range found {
		s += f.key + ";"
	}
	return s
}

func TestResourceFindings(t *testing.T) {
	cfg := config.Config{Nodes: []config.Node{{Name: "a"}}}
	limits := cfg.LimitsFor("a")
	healthy := metrics.Sample{MemTotal: 4 << 30, MemAvailable: 2 << 30, SwapUsed: 100 << 20, Load1: 0.5, CPUs: 2,
		UptimeSec: 99999, Disks: []metrics.Disk{{Mount: "/", UsedPct: 50, InodePct: 5}}}
	if got := keys(resourceFindings(&healthy, limits, config.Timing{})); got != "" {
		t.Errorf("健康的机器不该有异常：%s", got)
	}

	// 事故那台机器重启后的数据：可用内存看着还有 651M，真正的征兆是 Swap
	vultr := metrics.Sample{MemTotal: 950 << 20, MemAvailable: 651 << 20, SwapTotal: 11 << 30, SwapUsed: 2150 << 20, CPUs: 1, UptimeSec: 99999}
	if got := keys(resourceFindings(&vultr, limits, config.Timing{})); got != "swap;" {
		t.Errorf("得到 %s", got)
	}

	bad := metrics.Sample{MemTotal: 1000, MemAvailable: 50, SwapUsed: 1000, MemStall: 30, Blocked: 9, Load1: 9, CPUs: 1,
		UptimeSec: 60, Disks: []metrics.Disk{{Mount: "/", UsedPct: 95, InodePct: 99}}}
	if got := keys(resourceFindings(&bad, limits, config.Timing{})); got != "memory;swap;mem-stall;blocked;load;disk /;inode /;rebooted;" {
		t.Errorf("得到 %s", got)
	}
	for k := range limits {
		limits[k] = 0
	}
	if got := keys(resourceFindings(&bad, limits, config.Timing{})); got != "rebooted;" {
		t.Errorf("阈值写 0 应当关闭检查：%s", got)
	}
}

func TestSustainer(t *testing.T) {
	var s sustainer
	now := time.Unix(1000, 0)
	f := []finding{{key: "x", after: time.Minute}}
	if len(s.update("a", now, f)) != 0 || len(s.update("a", now.Add(50*time.Second), f)) != 0 {
		t.Error("不够久不该报")
	}
	if p := s.update("a", now.Add(time.Minute), f); len(p) != 1 || p[0].Since != 1000 {
		t.Errorf("得到 %v", p)
	}
	s.update("a", now.Add(70*time.Second), nil)
	if len(s.update("a", now.Add(80*time.Second), f)) != 0 {
		t.Error("中断后要重新计时")
	}
}

// 事故日志里两次报错之间最长隔了三十多分钟，这期间不能反复报恢复。
func TestKernelLogHolds(t *testing.T) {
	var k kernelLog
	now := time.Unix(1000, 0)
	k.add("virtio_net renamed", now)
	k.add("swapper/0: page allocation failure: order:0", now)
	k.add("swapper/0: page allocation failure: order:0", now.Add(35*time.Minute))
	if f := k.findings(now.Add(2*time.Hour), 2*time.Hour); len(f) != 1 || k.seen["kernel-page-alloc"].count != 2 || f[0].value != kernelBase {
		t.Errorf("得到 %v", f)
	}
	if f := k.findings(now.Add(3*time.Hour), 2*time.Hour); len(f) != 0 {
		t.Errorf("过期后应当清掉：%v", f)
	}
}

func TestCheckTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	checks := []config.Check{{Name: "api", TCP: ln.Addr().String()}}
	if f := checkFindings(context.Background(), checks, 0); len(f) != 0 {
		t.Errorf("端口开着：%v", f)
	}
	ln.Close()
	if f := checkFindings(context.Background(), checks, 0); keys(f) != "check api;" {
		t.Errorf("端口关了：%v", f)
	}
}
