# 开发

需要 `go.mod` 里写的 Go 版本。唯一的第三方依赖是 YAML 解析库。

```bash
go test ./...          # 约 40 秒，其中三节点真实网络测试占 35 秒
go test -short ./...   # 跳过它
sh build.sh            # 编译到 dist/
```

Windows 上可以编译和跑测试，但没有 `/proc`，常驻程序会报“采集不到系统状态”。发布的程序只支持 Linux。

## 测试

- `internal/agent/engine_test.go`：用虚拟时钟模拟集群，覆盖断网、DNS 坏、主节点挂、线路不通、假死、时好时坏等场景。**改判定逻辑先在这里加场景。**
- `internal/agent/agent_test.go`：三个节点走真实 TCP。
- `test/e2e.sh`：只在 CI 里运行，通过 ssh 和 sudo 装到 CI 机器的 systemd 上，再往内核日志写一条报错，检查能否收到告警。**截至 2026-12-31 还没有运行过**，竞态检测（`-race`）同样只在 CI 里跑。

## 踩过的坑

- Go 的 `http.Client` 超时后返回的错误看不出连接有没有建立，所以用 `httptrace` 自己记。
- `http.Client` 的错误文字带完整网址，会泄露 Telegram token，`telegram.go` 里只取内层错误。
- `systemd` 单元和脚本是嵌进程序的，Windows 上检出成 CRLF 会让 Linux 执行失败，由 `.gitattributes` 固定为 LF。
- 单元里不能加 `ProtectHome=yes`，否则 `/home` 单独分区时读不到它的用量。
