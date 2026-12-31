package netcheck

import (
	"context"
	"testing"
	"time"

	"github.com/ximo163/poke/internal/config"
)

func TestZZTiming(t *testing.T) {
	cfg, err := config.Parse([]byte("secret: \"0123456789012345678901234567890123456789\"\ntelegram: {token: t, chat_id: \"1\"}\nnodes: [{name: a, addrs: [1.1.1.1]}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	c := New(cfg.SelfCheck, "127.0.0.1:9")
	since := func(name string, f func() any) {
		s := time.Now()
		r := f()
		t.Logf("%-28s %6dms %v", name, time.Since(s).Milliseconds(), r)
	}
	ctx := context.Background()
	for _, a := range cfg.SelfCheck.IPs {
		since(a, func() any { return c.connect(ctx, a) })
	}
	for _, d := range cfg.SelfCheck.Domains {
		since(d, func() any { ips, err := lookup(ctx, c.system, d); return []any{ips, err} })
	}
	since("all", func() any { return c.Run(ctx) })
}
