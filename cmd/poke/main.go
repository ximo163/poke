// poke 是分布式的服务器健康监控：每台机器互相盯着，出事发 Telegram。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/ximo163/poke/internal/agent"
	"github.com/ximo163/poke/internal/config"
	"github.com/ximo163/poke/internal/deploy"
	"github.com/ximo163/poke/internal/netcheck"
	"github.com/ximo163/poke/internal/telegram"
)

const usage = `用法：
  poke init                 生成配置模板 poke.yaml
  poke deploy               按 poke.yaml 安装或更新所有机器（在主 VPS 上运行）
  poke status               从本机检查网络、Telegram 和其他机器
  poke uninstall <节点名>   停掉一台机器上的 poke，之后再把它从 poke.yaml 删掉并重新 deploy
  poke run                  常驻运行（由 systemd 启动，不用手动执行）

配置文件不在默认位置时，紧跟在命令后面加 -c <文件>。
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "错误："+err.Error())
		os.Exit(1)
	}
}

func run(ctx context.Context, name string, args []string) error {
	path := "poke.yaml"
	if name == "run" || name == "status" {
		path = config.InstalledPath
	}
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	fs.StringVar(&path, "c", path, "配置文件")
	fs.Parse(args)

	if name == "init" {
		return initConfig(path)
	}
	switch name {
	case "deploy", "status", "uninstall", "run":
	default:
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("没有 %s 这个命令", name)
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	switch name {
	case "run":
		return agent.Run(ctx, cfg)
	case "status":
		return agent.Status(ctx, cfg, os.Stdout)
	case "uninstall":
		n := cfg.Node(fs.Arg(0))
		if n == nil {
			return fmt.Errorf("配置里没有节点 %q", fs.Arg(0))
		}
		if err := deploy.New(os.Stdout).Uninstall(ctx, *n); err != nil {
			return err
		}
		fmt.Printf("%s 已停用。现在把它从 %s 的 nodes 里删掉，再运行 poke deploy，否则其他机器会报它失联\n", n.Name, path)
		return nil
	default:
		return deployAll(ctx, cfg)
	}
}

func deployAll(ctx context.Context, cfg *config.Config) error {
	err := deploy.New(os.Stdout).Deploy(ctx, cfg)
	text := fmt.Sprintf("✅ poke 已部署到 %d 台机器，互相都能连通。以后有异常会发到这里", len(cfg.Nodes))
	if err != nil {
		text = "⚠️ poke 部署完成，但" + err.Error()
	}
	checker := netcheck.New(cfg.SelfCheck, telegram.HostPort(cfg.Telegram))
	if e := telegram.New(cfg.Telegram, checker.DialContext).Send(ctx, text); e != nil {
		return errors.Join(err, fmt.Errorf("测试消息没发出去：%w", e))
	}
	fmt.Println("\n已发送一条 Telegram 测试消息，请确认收到")
	return err
}

func initConfig(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // 已存在就报错，不覆盖
	if err != nil {
		return err
	}
	if _, err := f.WriteString(config.Template()); err != nil {
		return err
	}
	fmt.Printf("已生成 %s，填好 telegram 和 nodes 后运行 poke deploy\n", path)
	return f.Close()
}
