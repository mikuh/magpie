# 用 Docker Compose 部署组织计费

适用于独占 80 和 443 端口的 Linux 主机。DNS 应指向主机，云防火墙须允许这两个 TCP 端口。保留受限的 SSH 管理入口。服务器需要 Docker Engine、Compose v2（支持 `--wait` 和 `pull --policy missing`）、BuildKit、Bash、curl、OpenSSL、flock 和 ss。在 Ubuntu 24.04 上可安装 `docker.io docker-buildx docker-compose-v2`。

## 首次安装

在本地确认 SSH 主机指纹，使用有 root 权限的 SSH 别名。请用实际别名和域名替换下面的示例。可用 `MAGPIE_SSH_CONFIG` 指定单独的 SSH 配置文件。

```bash
./deploy/billing/update.sh my-server api.example.com
```

脚本只上传当前 Git 提交的归档，在服务器构建无桌面版镜像。生产目录为 `/opt/magpie-billing`，域名和凭证只在首次安装时写入主机。应用以普通用户运行，配置位于 `config/`。数据库和证书持久化在独立的 Docker 卷里。数据库使用专用内部网络。只给网关挂载低权限账本角色的连接文件，超级用户口令仅供数据库使用。不要把 `secrets/`、配置、备份、启动输出和任何登录链接提交到版本库。插件能以服务账户读取配置和连接文件，务必限制受信任代码。

### 平台登录

打开 `https://api.example.com/admin/`。首次部署或首次从仅允许 SSH 的版本升级时，脚本在服务器的 `/opt/magpie-billing/secrets/admin-password` 生成随机平台密码。它可管理整个平台，包括上游配置和所有客户账本。仅在私密终端读取一次，保存到密码管理器，不要加在网址里。

```bash
ssh my-server 'cat /opt/magpie-billing/secrets/admin-password'
```

登录后默认进入 **组织管理**，从侧栏或手机底栏打开 **模型定价**、**用量统计** 和 **充值流水**。详见[平台对账](../../docs/organization-billing.zh-CN.md#平台对账)。

平台会话最长 12 小时，应用重启后需要重新登录。可从「设置 → 通用 → 账号」退出。同一来源连续输错五次后需等待，失败记录从首次出错起保留五分钟。组织令牌和模型密钥不能登录平台。保留 Caddy 对上游请求头的覆盖和组织、模型路由的 Cookie 过滤。此域名下只托管本项目。

后台端口仍只绑定宿主机 `127.0.0.1:3430`。紧急维护可在私密终端用 `./deploy/billing/admin.sh my-server` 建立独立 SSH 隧道，打开输出的私密链接，按 Ctrl-C 关闭。容器重启后该链接失效。

更换平台密码时，在服务器上以 root 执行以下命令。应用将短暂重启，现有平台会话失效。随后重新读取密码并更新密码管理器。

```bash
set -eu
umask 077
cd -P /opt/magpie-billing/current
file=/opt/magpie-billing/secrets/admin-password
openssl rand -hex 16 > "$file.new"
chown 65532:65532 "$file.new"
chmod 0400 "$file.new"
mv "$file.new" "$file"
docker compose --env-file compose.env up -d --no-deps --force-recreate --wait app
```

按[组织计费指南](../../docs/organization-billing.zh-CN.md)设置上游、模型价格、组织和充值。Compose 启用专用计费模式，已定价的组织请求可使用 API 上游和已配置的内置 Codex 订阅。登录 Codex 前请确认该账号可供组织使用，并核对可用模型和路由。镜像不含个人订阅的 CLI 和插件运行环境。新部署启用独立的人民币 PostgreSQL 账本，未导入任何本地服务数据。

客户入口为 `https://api.example.com/organization/` 和 `/v1` 下的 models、chat/completions、responses、messages。未登录访问平台数据接口会返回 404。Caddy 通过 Let's Encrypt 申请证书并在到期前[自动续订](https://caddyserver.com/docs/automatic-https)，请保持域名、端口、时间同步和 `/data` 卷可用。运维时检查证书剩余天数、Caddy 续订错误、磁盘和备份。按业务负载设置外层限流。

## 组织 API 密钥

首次安装或首次升级到支持重复复制的版本时，部署脚本在主机生成 `/opt/magpie-billing/secrets/billing-key`，仅挂载给应用。请单独加密备份此文件，限制访问权限。例行更新会复用它，数据库和配置的自动备份不包含它。恢复时将原文件放回同一路径，属主为 `65532:65532`，权限为 `0400`。不要用平台管理员密码替代，也不要直接重新生成。

[新密钥可重复复制](../../docs/organization-billing.zh-CN.md#再次复制-api-密钥)。升级前的密钥可以继续使用。签发新格式密钥后，请勿回退到只识别旧前缀的镜像。

## 更新和恢复

在本地切到待部署的提交，确认变更已检查，执行以下命令。更新沿用原域名。

```bash
./deploy/billing/update.sh my-server
```

新提交会触发数据库逻辑备份和配置归档，位置为 `backups/<UTC 时间>/`。另行加密保存异机副本，包括首次生成的凭证和证书。清理旧备份前先验证可以恢复。单机更新会短暂中断连接，建议低峰操作。脚本验证平台后台确实读取 PostgreSQL，再经 HTTPS 检查组织门户、未鉴权请求和平台路径隔离。验证失败或脚本收到中断信号时，尝试恢复上一版本的应用和代理，保留数据库后续写入。首次部署失败或旧版恢复后仍然无法验证时，脚本会停止公网代理。首次安装失败时可在排查端口、DNS、网络和容器日志后重试原命令，不要删除已有数据目录。破坏性数据库变更须单独安排迁移和恢复演练。需要手工回退时，从此前部署过的兼容提交重新执行更新脚本。

在服务器查看运行状态。不要执行会删除数据库和证书卷的 `down -v`。

```bash
cd -P /opt/magpie-billing/current
docker compose --env-file compose.env ps
docker compose --env-file compose.env logs --tail 30 edge
```

开发时可运行 `python3 -B deploy/billing/test_edge.py -v`，用本机 Caddy 测试临时 HTTPS 站点。可通过 `CADDY` 指定可执行文件。运行 `python3 -B deploy/billing/test_switch.py -v` 可用替身检查版本切换、终止信号及回退行为，无需访问服务器。
