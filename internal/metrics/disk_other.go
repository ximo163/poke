//go:build !linux

package metrics

// 只有 Linux 会真正运行；这里让其他系统能编译和跑测试。
func disks([]string) []Disk { return nil }
