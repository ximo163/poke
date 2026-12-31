package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/ximo163/poke/internal/config"
	"github.com/ximo163/poke/internal/netcheck"
	"github.com/ximo163/poke/internal/telegram"
	"github.com/ximo163/poke/internal/wire"
)

// Status 从本机检查一遍并打印结果，有任何一项不通就返回错误。
func Status(ctx context.Context, cfg *config.Config, out io.Writer) error {
	checker := netcheck.New(cfg.SelfCheck, telegram.HostPort(cfg.Telegram))
	client := wire.NewClient(wire.NewSealer(cfg.Secret), cfg.Port)

	var (
		wg    sync.WaitGroup
		net   netcheck.Result
		tgErr error
		lines = make([]string, len(cfg.Nodes))
		bad   = make([]bool, len(cfg.Nodes))
	)
	wg.Go(func() { net = checker.Run(ctx) })
	wg.Go(func() { tgErr = telegram.New(cfg.Telegram, checker.DialContext).Check(ctx) })
	for i, n := range cfg.Nodes {
		wg.Go(func() {
			addrs := n.Addrs
			if n.Name == cfg.Self {
				addrs = []string{"127.0.0.1"}
			}
			r, via, err := client.Ask(ctx, addrs, nil)
			if err == nil && r.From != n.Name {
				err = fmt.Errorf("这个地址上的节点其实是 %s", r.From)
			}
			if err != nil {
				bad[i] = true
				lines[i] = fmt.Sprintf("❌ %s（%s）：%s", n.Name, strings.Join(addrs, "、"), explain(err, cfg.Port))
				return
			}
			lines[i] = fmt.Sprintf("✅ %s（%s）", n.Name, via)
			if r.Metrics != nil {
				lines[i] += "：" + brief(r.Metrics)
			}
			for _, p := range r.Problems {
				lines[i] += "\n   · " + p.Title
			}
		})
	}
	wg.Wait()

	mark := func(ok bool, what, detail string) {
		if ok {
			fmt.Fprintln(out, "✅ "+what)
		} else {
			fmt.Fprintln(out, "❌ "+what+"："+detail)
		}
	}
	mark(net.NetOK, "本机上网", "自检目标全都连不上")
	mark(net.DNSOK, "本机域名解析", netcheck.DNSHint(resolvConf))
	detail := ""
	if tgErr != nil {
		detail = tgErr.Error()
	}
	mark(tgErr == nil, "Telegram", detail)
	failed := !net.NetOK || !net.DNSOK || tgErr != nil
	for i := range lines {
		fmt.Fprintln(out, lines[i])
		failed = failed || bad[i]
	}
	if failed {
		return errors.New("有检查没通过")
	}
	return nil
}

func explain(err error, port int) string {
	var ask *wire.AskError
	if !errors.As(err, &ask) {
		return err.Error()
	}
	switch ask.Failure {
	case wire.Refused:
		return fmt.Sprintf("机器有响应，但 %d 端口没人监听，或被防火墙拒绝", port)
	case wire.Hung:
		return "能建立连接，但程序不回应"
	case wire.Rejected:
		return "密钥对不上，重新 poke deploy"
	default:
		return fmt.Sprintf("连接超时。检查云厂商的安全组和防火墙有没有放行 TCP %d", port)
	}
}
