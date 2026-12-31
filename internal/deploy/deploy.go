// Package deploy 通过 ssh 把 poke 装到所有机器上。
package deploy

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ximo163/poke/internal/config"
)

//go:embed poke.service
var unit []byte

const (
	binaryPath = "/usr/local/bin/poke"
	unitPath   = "/etc/systemd/system/poke.service"
	stepLimit  = 5 * time.Minute // 跨洋传输十来兆可能很慢
)

// Runner 在目标机器上以 root 执行一段 shell。
type Runner interface {
	Run(ctx context.Context, script string, stdin []byte) (string, error)
}

// Deployer 的 Connect 和 Binary 在测试里会被替换。
type Deployer struct {
	Connect func(n config.Node) Runner
	Binary  func(arch string) ([]byte, error)
	Out     io.Writer
	Settle  time.Duration // 全部启动后等多久再互相检查
}

func New(out io.Writer) *Deployer {
	return &Deployer{Connect: connect, Binary: findBinary, Out: out, Settle: 3 * time.Second}
}

// Deploy 安装或更新所有机器。某台失败不影响其他机器，最后一起报错。
func (d *Deployer) Deploy(ctx context.Context, cfg *config.Config) error {
	var mu sync.Mutex
	failed := map[string]bool{}
	say := func(node, text string) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(d.Out, "[%s] %s\n", node, strings.ReplaceAll(strings.TrimSpace(text), "\n", "\n    "))
	}
	// 每个阶段都等所有机器做完再往下走。先全部传好再一起重启，
	// 这样先启动的机器不会因为别人还没装好而告警。
	phase := func(work func(config.Node, Runner) (string, error)) {
		var todo []config.Node // 先定好名单：开工后 failed 会被并发修改
		for _, n := range cfg.Nodes {
			if !failed[n.Name] {
				todo = append(todo, n)
			}
		}
		var wg sync.WaitGroup
		for _, n := range todo {
			wg.Go(func() {
				out, err := work(n, d.Connect(n))
				if err != nil {
					say(n.Name, "失败："+err.Error())
					mu.Lock()
					failed[n.Name] = true
					mu.Unlock()
					return
				}
				say(n.Name, out)
			})
		}
		wg.Wait()
	}

	phase(func(n config.Node, r Runner) (string, error) { return d.upload(ctx, cfg, n, r) })
	phase(func(n config.Node, r Runner) (string, error) {
		_, err := r.Run(ctx, startScript(cfg, n), nil)
		return "已启动", err
	})
	select {
	case <-time.After(d.Settle):
	case <-ctx.Done():
		return ctx.Err()
	}
	fmt.Fprintln(d.Out, "\n从每台机器检查自己的网络和到其他机器的连接：")
	phase(func(n config.Node, r Runner) (string, error) {
		out, err := r.Run(ctx, binaryPath+" status", nil)
		if err != nil {
			return "", err
		}
		return out, nil
	})

	if len(failed) > 0 {
		var names []string
		for _, n := range cfg.Nodes {
			if failed[n.Name] {
				names = append(names, n.Name)
			}
		}
		return fmt.Errorf("有问题的机器：%s", strings.Join(names, "、"))
	}
	return nil
}

func (d *Deployer) upload(ctx context.Context, cfg *config.Config, n config.Node, r Runner) (string, error) {
	out, err := r.Run(ctx, `command -v systemctl >/dev/null || { echo "没有 systemd，不支持" >&2; exit 1; }; uname -sm`, nil)
	if err != nil {
		return "", err
	}
	arch, err := goArch(strings.TrimSpace(out))
	if err != nil {
		return "", err
	}
	bin, err := d.Binary(arch)
	if err != nil {
		return "", err
	}
	conf, err := cfg.ForNode(n.Name)
	if err != nil {
		return "", err
	}
	for _, f := range []struct {
		path, mode string
		data       []byte
	}{
		{binaryPath, "755", bin},
		{config.InstalledPath, "600", conf}, // 含密钥，只有 root 能读
		{unitPath, "644", unit},
	} {
		if _, err := r.Run(ctx, writeScript(f.path, f.mode), f.data); err != nil {
			return "", fmt.Errorf("写 %s：%w", f.path, err)
		}
	}
	return "已传输（" + arch + "）", nil
}

// 先写临时文件再改名：传到一半断开不会留下残缺文件，也能替换正在运行的程序。
func writeScript(path, mode string) string {
	return fmt.Sprintf(`set -e; mkdir -p %s; umask 077; cat > %s.new; chmod %s %s.new; mv -f %s.new %s`,
		filepath.ToSlash(filepath.Dir(path)), path, mode, path, path, path)
}

func startScript(cfg *config.Config, self config.Node) string {
	var b strings.Builder
	b.WriteString("set -e\n")
	// ufw 开着时放行其他节点，否则心跳进不来
	b.WriteString("if command -v ufw >/dev/null && LC_ALL=C ufw status | grep -q '^Status: active'; then\n:\n")
	for _, n := range cfg.Nodes {
		if n.Name == self.Name {
			continue
		}
		for _, a := range n.Addrs {
			fmt.Fprintf(&b, "ufw allow proto tcp from %s to any port %d comment poke >/dev/null\n", a, cfg.Port)
		}
	}
	b.WriteString(`fi
systemctl daemon-reload
systemctl enable poke >/dev/null 2>&1
systemctl restart poke
sleep 2
systemctl is-active --quiet poke || { journalctl -u poke -n 20 --no-pager >&2; exit 1; }
`)
	return b.String()
}

// Uninstall 让一台机器退出监控。文件留在原处，只停服务。
func (d *Deployer) Uninstall(ctx context.Context, n config.Node) error {
	_, err := d.Connect(n).Run(ctx, "systemctl disable --now poke", nil)
	return err
}

func goArch(uname string) (string, error) {
	switch uname {
	case "Linux x86_64":
		return "amd64", nil
	case "Linux aarch64":
		return "arm64", nil
	}
	return "", fmt.Errorf("不支持这种系统：%s", uname)
}

// findBinary 找给目标机器用的程序：同目录的 poke-linux-<架构>，或者正在运行的自己。
func findBinary(arch string) ([]byte, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	name := "poke-linux-" + arch
	b, err := os.ReadFile(filepath.Join(filepath.Dir(exe), name))
	if errors.Is(err, os.ErrNotExist) && runtime.GOOS == "linux" && runtime.GOARCH == arch {
		return os.ReadFile(exe)
	}
	if err != nil {
		return nil, fmt.Errorf("需要 %s，把它放到 %s", name, filepath.Dir(exe))
	}
	return b, nil
}

type command struct{ args []string }

func connect(n config.Node) Runner {
	if n.SSH == "local" {
		return command{nil}
	}
	target := n.SSH
	if target == "" {
		target = "root@" + n.Addrs[0]
	}
	return command{[]string{"ssh",
		"-o", "BatchMode=yes", // 没配好密钥就直接报错，不停在密码提示上
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=10",
		"-o", "StrictHostKeyChecking=accept-new", // 第一次连接自动记住，以后变了会拒绝
		"--", target}}
}

func (c command) Run(ctx context.Context, script string, stdin []byte) (string, error) {
	// 不是 root 就用免密 sudo
	script = "if [ \"$(id -u)\" = 0 ]; then exec sh -c " + quote(script) + "; else exec sudo -n sh -c " + quote(script) + "; fi"
	args := append(append([]string{}, c.args...), "sh -c "+quote(script))
	if c.args == nil {
		args = []string{"sh", "-c", script}
	}
	ctx, cancel := context.WithTimeout(ctx, stepLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		text := strings.TrimSpace(out.String() + "\n" + errOut.String())
		if ctx.Err() != nil {
			err = errors.New("超时")
		}
		if text == "" {
			return "", err
		}
		return "", fmt.Errorf("%w\n%s", err, text)
	}
	return out.String(), nil
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
