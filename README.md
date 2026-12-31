# poke

多台 VPS 互相监视，出事发 Telegram。单个 Go 程序，不需要数据库，也不用登录每台机器安装。

- 主节点负责汇报，它挂了由下一台自动接管。
- 说别人挂了之前，先确认自己能访问 Google、微软等外网地址。自己断网时不会乱报。
- 某台的域名解析坏了会单独说明是 DNS 的问题，并且照样能把告警发出来。
- 不只报“挂了”：内核申请不到内存、Swap 堆积、进程卡死等前兆会提前告警，变严重时再报，并点名谁占的内存最多。
- 机器失联后，由其他机器还原它最后一小时的经过。

## 使用

前提：主 VPS 能用 ssh 密钥登录其他机器（root，或有免密 sudo 的用户），各机器是带 systemd 的 Linux（x86_64 或 arm64）。

1. 编译，把 `dist` 目录传到主 VPS：

   ```bash
   sh build.sh
   ssh root@主VPS mkdir -p poke
   scp dist/* root@主VPS:poke/
   ```

2. 在主 VPS 上生成配置，填好 Telegram 和各台机器：

   ```bash
   cd poke
   chmod +x poke-linux-*
   ./poke-linux-amd64 init
   vi poke.yaml
   ```

3. 安装。它会装好每台机器、检查两两是否连通，并发一条测试消息：

   ```bash
   ./poke-linux-amd64 deploy
   ```

如果提示某台连接超时，到云厂商的安全组里放行 TCP 19610。系统里的 ufw 会自动放行，其他防火墙要自己放行。

增加机器、改阈值、更新版本，都是改完 `poke.yaml` 后再运行一次 `deploy`。去掉一台机器先运行 `uninstall <节点名>`。

`poke.yaml` 含有密钥和机器地址，不要提交到 git。

- 行为约定：[specs/product.md](specs/product.md)
- 实现和取舍：[docs/architecture.md](docs/architecture.md)
- 构建和测试：[docs/development.md](docs/development.md)
