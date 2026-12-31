package agent

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/ximo163/poke/internal/config"
	"github.com/ximo163/poke/internal/wire"
)

// 刚启动就来问，也要很快得到完整的报告：deploy 装完马上会检查。
func TestFirstAnswerIsComplete(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().(*net.TCPAddr)
	cfg, err := config.Parse([]byte(`
self: a
secret: "` + strings.Repeat("s", 32) + `"
telegram: {token: t, chat_id: "1", api: "http://` + addr.String() + `"}
self_check: {ips: ["` + addr.String() + `"], domains: ["127.0.0.1"]}
nodes: [{name: a, addrs: [127.0.0.1]}]
`))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serve(ctx, cfg, ln)
	start := time.Now()
	r, _, err := wire.NewClient(wire.NewSealer(cfg.Secret), addr.Port).Ask(ctx, []string{"127.0.0.1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Metrics == nil || !r.CanNotify {
		t.Errorf("第一次应答不完整：%+v", r)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("启动太慢：%s", d)
	}
}
