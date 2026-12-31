package metrics

import (
	"cmp"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const maxUsers = 8

// Usage 是一个容器或一类进程占用的内存，含被挤到 Swap 里的部分。
type Usage struct {
	Name      string `json:"name"`                // 进程名；容器则是容器名，查不到时是短编号
	Container string `json:"container,omitempty"` // 容器编号
	Bytes     uint64 `json:"bytes"`
}

var dockerID = regexp.MustCompile(`docker[-/]([0-9a-f]{64})`)

// ReadUsage 找出占内存最多的容器和进程。同一个容器的进程合在一起算，同名进程也是。
func ReadUsage(proc string) []Usage {
	sum := map[Usage]uint64{}
	dirs, _ := filepath.Glob(filepath.Join(proc, "[0-9]*"))
	for _, dir := range dirs {
		b, err := os.ReadFile(filepath.Join(dir, "status"))
		if err != nil {
			continue // 进程刚退出
		}
		var u Usage
		kb := map[string]uint64{}
		for line := range strings.Lines(string(b)) {
			key, value, _ := strings.Cut(line, ":")
			switch key {
			case "Name":
				u.Name = strings.TrimSpace(value)
			case "RssAnon", "VmSwap": // 不算共享的程序文件，否则同一份会算很多遍
				if f := strings.Fields(value); len(f) > 0 {
					kb[key], _ = strconv.ParseUint(f[0], 10, 64)
				}
			}
		}
		bytes := (kb["RssAnon"] + kb["VmSwap"]) << 10
		if bytes == 0 {
			continue // 内核线程
		}
		if cg, err := os.ReadFile(filepath.Join(dir, "cgroup")); err == nil {
			if m := dockerID.FindSubmatch(cg); m != nil {
				id := string(m[1])
				u = Usage{Name: id[:12], Container: id}
			}
		}
		sum[u] += bytes
	}
	out := make([]Usage, 0, len(sum))
	for u, n := range sum {
		u.Bytes = n
		out = append(out, u)
	}
	slices.SortFunc(out, func(a, b Usage) int {
		return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), cmp.Compare(a.Name, b.Name))
	})
	return out[:min(len(out), maxUsers)]
}
