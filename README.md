# LogMonitoring

实时监控指定日志文件，在连续一段时间无新日志时自动通过 `supervisorctl restart <name>` 重启指定程序。

## 功能特点
- 持续 tail 指定日志文件，支持文件截断/轮转后自动恢复读取。
- 支持监控多个日志文件；任意一个文件超过阈值无输出即触发重启。
- 默认 30 分钟无新日志则触发一次重启（每个 job 可配置）。
- 优雅退出：响应 `SIGINT` / `SIGTERM`。
- 支持 YAML 配置文件集中配置 program 名称、日志文件、超时阈值。
- fsnotify 事件触发，尽量低延迟读取，新平台不支持时自动回退到轮询。
- 跨平台构建脚本，产出 Linux/macOS/Windows、amd64/arm64 二进制。
- 支持后台运行：`-d` 自动转后台，无需追加 `&`，自身日志写到 `logs/logmonitoring.log`。

## 使用说明
要求：Go 1.20+，目标机器需已安装 `supervisorctl` 并配置好对应的 program 名称。

### 直接运行
```bash
go run . -c config.yaml
```

### 编译运行
```bash
go build -o logmonitor .
./logmonitor -c config.yaml
```

### 使用配置文件（YAML）
```bash
./logmonitor -c config.yaml
```

示例 `config.yaml`（支持多个 program，对应各自日志路径与超时时间）：
```yaml
# 轮询间隔（fsnotify 事件触发时仍会读；平台不支持事件时只用轮询）
interval: 2s

jobs:
  - program: service_a
    log_files:
      - /var/log/service_a/app.log
      - /var/log/service_a/job.log
    idle: 30m         # 该程序多久无日志才重启

  - program: service_b
    log_files:
      - /var/log/service_b/app.log
    idle: 45m
```

### 参数
- `-c` / `--config`：必填，YAML 配置文件路径。
- `-d` / `--daemon`：可选，后台运行。不带 `-d` 时在前台输出日志，不写文件；带 `-d` 时自动以守护进程运行，日志写入当前程序目录下的 `logs/logmonitoring.log`。

### 行为说明
1. 启动时从当前文件末尾开始读，只关注后续新增内容。
2. 支持多个日志文件；每个轮询周期仅输出每个文件读到的最后一行（前缀 `[tail <path>]`），不会全量打印。
3. 同一 program 下所有被监控的日志文件都超过配置的 `idle` 无新内容时执行 `supervisorctl restart <name>` 并记录输出。
4. 不加 `-d`：日志直接输出到控制台，不写文件；加 `-d`：程序自身输出写入 `logs/logmonitoring.log`。
5. 收到 `Ctrl+C` 或终止信号后安全退出。

## 跨平台构建
使用内置脚本一次性产出常见平台/架构的二进制：
```bash
bash build.sh
```
输出会放到 `dist/`，命名格式：`logmonitoring_<GOOS>_<GOARCH>`（Windows 带 `.exe`）。

如需自定义文件名，传入环境变量：
```bash
APP_NAME=mytool bash build.sh
```

若只需单一平台的交叉编译，可手动指定：
```bash
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o dist/logmonitor_linux_arm64 .
```
