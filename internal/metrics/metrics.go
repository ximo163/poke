// Package metrics 从 /proc 读取本机状态。
package metrics

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Sample 是一次采样，内存单位是字节。
type Sample struct {
	MemTotal     uint64  `json:"mem_total"`
	MemAvailable uint64  `json:"mem_available"`
	SwapTotal    uint64  `json:"swap_total"`
	SwapUsed     uint64  `json:"swap_used"`
	MemStall     float64 `json:"mem_stall"` // 最近一分钟所有进程都在等内存的时间占比；内核不支持时为 0
	Load1        float64 `json:"load1"`
	CPUs         int     `json:"cpus"`
	Blocked      int     `json:"blocked"` // 不可中断睡眠（D 状态）的进程数
	UptimeSec    int64   `json:"uptime_sec"`
	Disks        []Disk  `json:"disks,omitempty"`
	Users        []Usage `json:"users,omitempty"` // 占内存最多的，由调用方填
}

type Disk struct {
	Mount    string  `json:"mount"`
	UsedPct  float64 `json:"used_pct"`
	InodePct float64 `json:"inode_pct"`
}

// Read 采样一次。proc 正常是 /proc，测试时换成样本目录。
func Read(proc string) (*Sample, error) {
	s := &Sample{CPUs: runtime.NumCPU()}

	mem, err := os.ReadFile(filepath.Join(proc, "meminfo"))
	if err != nil {
		return nil, err
	}
	kb := map[string]uint64{}
	for line := range strings.Lines(string(mem)) {
		if name, rest, ok := strings.Cut(line, ":"); ok {
			if f := strings.Fields(rest); len(f) > 0 {
				kb[name], _ = strconv.ParseUint(f[0], 10, 64)
			}
		}
	}
	if kb["MemTotal"] == 0 {
		return nil, fmt.Errorf("%s/meminfo 里没有 MemTotal", proc)
	}
	s.MemTotal, s.MemAvailable = kb["MemTotal"]<<10, kb["MemAvailable"]<<10
	s.SwapTotal, s.SwapUsed = kb["SwapTotal"]<<10, (kb["SwapTotal"]-kb["SwapFree"])<<10

	if f := fields(filepath.Join(proc, "loadavg")); len(f) > 0 {
		s.Load1, _ = strconv.ParseFloat(f[0], 64)
	}
	if f := fields(filepath.Join(proc, "uptime")); len(f) > 0 {
		up, _ := strconv.ParseFloat(f[0], 64)
		s.UptimeSec = int64(up)
	}
	s.MemStall = memStall(filepath.Join(proc, "pressure", "memory"))
	s.Blocked = blocked(proc)
	if mounts, err := os.ReadFile(filepath.Join(proc, "self", "mounts")); err == nil {
		s.Disks = disks(realMounts(string(mounts)))
	}
	return s, nil
}

func fields(path string) []string {
	b, _ := os.ReadFile(path)
	return strings.Fields(string(b))
}

// memStall 取 "full avg10=0.00 avg60=1.23 ..." 里的 avg60。
func memStall(path string) float64 {
	b, _ := os.ReadFile(path)
	for line := range strings.Lines(string(b)) {
		if rest, ok := strings.CutPrefix(line, "full "); ok {
			for _, f := range strings.Fields(rest) {
				if v, ok := strings.CutPrefix(f, "avg60="); ok {
					n, _ := strconv.ParseFloat(v, 64)
					return n
				}
			}
		}
	}
	return 0
}

func blocked(proc string) int {
	stats, _ := filepath.Glob(filepath.Join(proc, "[0-9]*", "stat"))
	n := 0
	for _, p := range stats {
		b, err := os.ReadFile(p)
		if err != nil {
			continue // 进程刚退出
		}
		// 格式是 "pid (名字) 状态 ..."，名字里可能有空格和括号，所以从最后一个 ) 往后看
		if i := bytes.LastIndexByte(b, ')'); i >= 0 && i+2 < len(b) && b[i+2] == 'D' {
			n++
		}
	}
	return n
}

// realMounts 只留真实磁盘，每个设备只算一次（Docker 会把同一块盘挂很多次）。
func realMounts(mounts string) []string {
	seen := map[string]bool{}
	var out []string
	for line := range strings.Lines(mounts) {
		f := strings.Fields(line)
		if len(f) < 3 || !strings.HasPrefix(f[0], "/dev/") || strings.HasPrefix(f[0], "/dev/loop") || seen[f[0]] {
			continue
		}
		seen[f[0]] = true
		out = append(out, f[1])
	}
	return out
}
