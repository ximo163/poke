#!/bin/bash
# 在真实的 Linux 上走一遍安装和告警。只给 CI 用：会往本机装 poke 服务。
set -euo pipefail
cd "$(dirname "$0")/.."
[ "${CI:-}" = true ] || { echo "只能在 CI 里运行"; exit 1; }
work=$(mktemp -d)
messages=$work/messages.txt
touch "$messages"
python3 test/telegram.py "$messages" 127.0.0.1 &
trap 'kill %1; sudo journalctl -u poke --no-pager | tail -50; echo "--- 收到的消息"; cat "$messages"' EXIT

# 用普通用户加免密 sudo 登录，和很多云主机一样
mkdir -p ~/.ssh && chmod 700 ~/.ssh
ssh-keygen -q -t ed25519 -N '' -f ~/.ssh/id_ed25519
cat ~/.ssh/id_ed25519.pub >> ~/.ssh/authorized_keys
chmod 600 ~/.ssh/authorized_keys
chmod go-w ~
sudo systemctl start ssh

# 一个真的占着 800M 内存的容器，看告警能不能点出它的名字
docker run -d --name hog python:3-alpine python -c "x = b'x' * (800 << 20); import time; time.sleep(9999)" >/dev/null
sleep 5

cat > "$work/poke.yaml" <<YAML
secret: "$(openssl rand -hex 32)"
telegram: {token: t, chat_id: "1", api: "http://127.0.0.1:8099"}
limits: {mem_available_pct: 100} # 让内存告警一定触发
timing: {sustain: 5s}
nodes:
  - {name: ci, addrs: [127.0.0.1], ssh: "$USER@127.0.0.1"}
YAML

wait_for() {
  for _ in $(seq 60); do grep -q "$1" "$messages" && return; sleep 1; done
  echo "没等到：$1"; exit 1
}

./dist/poke-linux-amd64 deploy -c "$work/poke.yaml"
wait_for '已部署到 1 台机器'

# 含密钥的配置只有 root 能读
[ "$(sudo stat -c '%a %U' /etc/poke/config.yaml)" = "600 root" ]
sudo poke status | tee "$work/status.txt"
grep -q '磁盘 /' "$work/status.txt"

echo 'freqtrade: page allocation failure: order:0, mode:0x820(GFP_ATOMIC)' | sudo tee /dev/kmsg >/dev/null
wait_for '内核报错：申请不到内存'
wait_for '内存快用完了'
wait_for '占内存最多'
wait_for '· 容器 hog 8[0-9][0-9]M'

ps -o rss=,args= -C poke

# 再部署一次就是更新，要能替换正在运行的程序
./dist/poke-linux-amd64 deploy -c "$work/poke.yaml"
./dist/poke-linux-amd64 uninstall -c "$work/poke.yaml" ci
if systemctl is-active --quiet poke; then echo "卸载后服务还在运行"; exit 1; fi
echo 通过
