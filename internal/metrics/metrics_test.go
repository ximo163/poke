package metrics

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, root, name, text string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// 数值取自事故那台机器的 free -h：950M 内存，11G Swap 用了 2.1G。
func TestRead(t *testing.T) {
	proc := t.TempDir()
	write(t, proc, "meminfo", "MemTotal:         972800 kB\nMemFree:          109568 kB\nMemAvailable:     666624 kB\nSwapTotal:      11534336 kB\nSwapFree:        9332736 kB\nHugePages_Total:       0\n")
	write(t, proc, "loadavg", "35.10 20.00 9.00 3/400 12345\n")
	write(t, proc, "uptime", "5011200.55 1000.00\n")
	write(t, proc, "pressure/memory", "some avg10=9.00 avg60=50.00 avg300=1.00 total=1\nfull avg10=1.00 avg60=23.45 avg300=0.50 total=1\n")
	write(t, proc, "1/stat", "1 (systemd) D 0 1 1\n")
	write(t, proc, "20/stat", "20 (jbd2/vda2-8) D 2 0 0\n")
	write(t, proc, "30/stat", "30 (weird) D name) S 2 0 0\n")
	write(t, proc, "40/stat", "40 (python) R 2 0 0\n")

	s, err := Read(proc)
	if err != nil {
		t.Fatal(err)
	}
	if s.MemTotal != 950<<20 || s.MemAvailable != 651<<20 || s.SwapUsed != 2150<<20 {
		t.Errorf("内存不对：%+v", s)
	}
	if s.Load1 != 35.1 || s.UptimeSec != 5011200 || s.MemStall != 23.45 || s.Blocked != 2 {
		t.Errorf("其他指标不对：%+v", s)
	}
}

func TestReadWithoutPressure(t *testing.T) {
	proc := t.TempDir()
	write(t, proc, "meminfo", "MemTotal: 100 kB\nMemAvailable: 50 kB\n")
	if s, err := Read(proc); err != nil || s.MemStall != 0 || s.SwapUsed != 0 {
		t.Errorf("老内核没有 pressure 也应能用：%+v %v", s, err)
	}
	if _, err := Read(t.TempDir()); err == nil {
		t.Error("读不到 meminfo 应当报错")
	}
}

func TestRealMounts(t *testing.T) {
	got := realMounts(`/dev/vda2 / ext4 rw 0 0
tmpfs /run tmpfs rw 0 0
/dev/loop3 /snap/core/1 squashfs ro 0 0
/dev/vda2 /var/lib/docker/x ext4 rw 0 0
/dev/vdb1 /data ext4 rw 0 0
overlay /var/lib/docker/overlay2/x/merged overlay rw 0 0
`)
	if len(got) != 2 || got[0] != "/" || got[1] != "/data" {
		t.Errorf("得到 %v", got)
	}
}

func TestMatchKernel(t *testing.T) {
	for line, want := range map[string]string{
		"freqtrade: page allocation failure: order:0, mode:0x820(GFP_ATOMIC)":    "kernel-page-alloc",
		"INFO: task jbd2/vda2-8:250 blocked for more than 122 seconds.":          "kernel-hung",
		"Out of memory: Killed process 1234 (python) total-vm:1kB":               "kernel-oom",
		"Memory cgroup out of memory: Killed process 1234 (python) total-vm:1kB": "kernel-oom",
		"EXT4-fs (vda2): Remounting filesystem read-only":                        "kernel-readonly",
		"virtio_net virtio0 enp1s0: renamed from eth0":                           "",
		"rcu: RCU restricting CPUs from NR_CPUS=8192 to nr_cpu_ids=1.":           "",
	} {
		if e, _ := MatchKernel(line); e.Key != want {
			t.Errorf("%q 得到 %q，应为 %q", line, e.Key, want)
		}
	}
}

func TestReadUsage(t *testing.T) {
	proc := t.TempDir()
	id := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	add := func(pid, name, anon, swap, cgroup string) {
		write(t, proc, pid+"/status", "Name:\t"+name+"\nVmRSS:\t999999 kB\nRssAnon:\t"+anon+" kB\nVmSwap:\t"+swap+" kB\n")
		write(t, proc, pid+"/cgroup", cgroup)
	}
	add("10", "freqtrade", "102400", "204800", "0::/system.slice/docker-"+id+".scope\n")
	add("11", "ccxt_ws", "1024", "0", "12:memory:/docker/"+id+"\n") // cgroup v1 的写法
	add("20", "python3", "51200", "0", "0::/user.slice\n")
	add("21", "python3", "51200", "0", "0::/user.slice\n")
	write(t, proc, "2/status", "Name:\tkswapd0\n") // 内核线程

	got := ReadUsage(proc)
	if len(got) != 2 || got[0] != (Usage{id[:12], id, 301 << 20}) || got[1] != (Usage{"python3", "", 100 << 20}) {
		t.Errorf("得到 %+v", got)
	}
}
