package deploy

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/ximo163/poke/internal/config"
)

const conf = `
secret: "0123456789012345678901234567890123456789"
telegram: {token: "t", chat_id: "1"}
nodes:
  - {name: a, addrs: [1.1.1.1], ssh: local}
  - {name: b, addrs: [2.2.2.2, 100.64.0.2]}
  - {name: c, addrs: [3.3.3.3], ssh: "ssh://root@3.3.3.3:2222"}
`

type fake struct {
	mu    sync.Mutex
	log   []string // "节点 动作"
	files map[string]string
	fail  string // 这个节点连不上
}

type fakeRunner struct {
	f    *fake
	node string
}

func (r fakeRunner) Run(_ context.Context, script string, stdin []byte) (string, error) {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	if r.node == r.f.fail {
		return "", errors.New("Permission denied (publickey)")
	}
	switch {
	case strings.Contains(script, "uname"):
		if r.node == "c" {
			return "Linux aarch64\n", nil
		}
		return "Linux x86_64\n", nil
	case strings.Contains(script, "cat > "):
		_, rest, _ := strings.Cut(script, "cat > ")
		path, _, _ := strings.Cut(rest, ".new")
		r.f.files[r.node+":"+path] = string(stdin)
		r.f.log = append(r.f.log, "write")
	case strings.Contains(script, "restart poke"):
		r.f.files[r.node+":start"] = script
		r.f.log = append(r.f.log, "start")
	case strings.HasSuffix(script, " status"):
		r.f.log = append(r.f.log, "status")
	}
	return "", nil
}

func run(t *testing.T, failing string) (*fake, string, error) {
	cfg, err := config.Parse([]byte(conf))
	if err != nil {
		t.Fatal(err)
	}
	f := &fake{files: map[string]string{}, fail: failing}
	var out bytes.Buffer
	d := &Deployer{Out: &out,
		Connect: func(n config.Node) Runner { return fakeRunner{f, n.Name} },
		Binary:  func(arch string) ([]byte, error) { return []byte("bin-" + arch), nil }}
	err = d.Deploy(context.Background(), cfg)
	return f, out.String(), err
}

func TestDeploy(t *testing.T) {
	f, out, err := run(t, "")
	if err != nil {
		t.Fatal(err, out)
	}
	if f.files["b:"+binaryPath] != "bin-amd64" || f.files["c:"+binaryPath] != "bin-arm64" {
		t.Error("应按每台机器的架构选程序")
	}
	if c := f.files["b:"+config.InstalledPath]; !strings.HasPrefix(c, "self: b\n") {
		t.Errorf("配置里应写明是哪台：%s", c)
	}
	if s := f.files["a:start"]; !strings.Contains(s, "from 100.64.0.2 to any port 19610") || strings.Contains(s, "1.1.1.1") {
		t.Errorf("防火墙应放行其他节点的全部地址：%s", s)
	}
	if got := strings.Join(f.log, " "); got != "write write write write write write write write write start start start status status status" {
		t.Errorf("必须全部传完才启动，全部启动完才检查：%s", got)
	}
}

func TestDeployContinuesPastFailure(t *testing.T) {
	f, out, err := run(t, "b")
	if err == nil || !strings.Contains(err.Error(), "b") || !strings.Contains(out, "Permission denied") {
		t.Errorf("应指出 b 失败：%v\n%s", err, out)
	}
	if f.files["a:start"] == "" || f.files["c:start"] == "" {
		t.Error("其他机器应照常装好")
	}
}

func TestSSHCommand(t *testing.T) {
	args := connect(config.Node{Addrs: []string{"2.2.2.2"}}).(command).args
	if args[len(args)-1] != "root@2.2.2.2" {
		t.Errorf("没写 ssh 时默认 root@第一个地址：%v", args)
	}
}

// 用真的 sh 执行写文件脚本，确认引号、标准输入和权限都对。
func TestWriteScript(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("没有 sh")
	}
	dir := strings.ReplaceAll(t.TempDir(), `\`, "/")
	path := dir + "/sub/config.yaml"
	want := "self: it's 'b'\n$HOME\x00\xff"
	for range 2 { // 第二次覆盖已有文件
		cmd := exec.Command(sh, "-c", "sh -c "+quote(writeScript(path, "600")))
		cmd.Stdin = strings.NewReader(want)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	got, err := exec.Command(sh, "-c", "cat "+quote(path)+"; ls "+quote(dir+"/sub")).Output()
	if err != nil || string(got) != want+"config.yaml\n" {
		t.Errorf("得到 %q %v", got, err)
	}
	for _, s := range []string{string(unit), startScript(&config.Config{Port: 1}, config.Node{})} {
		if strings.Contains(s, "\r") {
			t.Error("发到 Linux 的内容不能有 CRLF")
		}
	}
	check := exec.Command(sh, "-n")
	check.Stdin = strings.NewReader(startScript(&config.Config{Port: 1, Nodes: []config.Node{{Name: "x", Addrs: []string{"1.1.1.1"}}}}, config.Node{}))
	if out, err := check.CombinedOutput(); err != nil {
		t.Errorf("启动脚本语法不对：%s", out)
	}
}
