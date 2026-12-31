package metrics

import (
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
)

// KernelEvent 是一类值得立刻告警的内核日志。
type KernelEvent struct {
	Key, Title string
	match      string
}

var kernelEvents = []KernelEvent{
	{"kernel-page-alloc", "内核申请不到内存", "page allocation failure"},
	{"kernel-hung", "有进程卡死", "blocked for more than"},
	{"kernel-oom", "内存耗尽，内核杀掉了进程", "Killed process"},
	{"kernel-readonly", "磁盘出错，变成只读", "Remounting filesystem read-only"},
}

// MatchKernel 判断一行内核日志是不是需要告警的事件。
func MatchKernel(line string) (KernelEvent, bool) {
	for _, e := range kernelEvents {
		if strings.Contains(line, e.match) {
			return e, true
		}
	}
	return KernelEvent{}, false
}

// FollowKernel 从现在起逐行读内核日志，一直阻塞到出错为止。
func FollowKernel(path string, line func(string)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	buf := make([]byte, 8<<10)
	for {
		n, err := f.Read(buf) // /dev/kmsg 每次读出一条
		if errors.Is(err, syscall.EPIPE) {
			continue // 日志刷得太快，有几条被覆盖了
		}
		if err != nil {
			return err
		}
		// 格式是 "优先级,序号,时间,标志;正文\n 附加字段"
		if _, text, ok := strings.Cut(string(buf[:n]), ";"); ok {
			text, _, _ = strings.Cut(text, "\n")
			line(text)
		}
	}
}
