# 运维

## 服务和日志

```bash
systemctl status nodebridge-hub
systemctl status nodebridge-node
journalctl -u nodebridge-hub -f
journalctl -u nodebridge-node -f
```

手动运行时输出日志到 stderr。hub 审计在管理员控制台“最近操作”展示。健康检查：

```bash
# 使用生成的证书直接信任本机 hub
curl --cacert /var/lib/nodebridge/hub/tls.pem https://你的VPS公网IP:9443/api/health

# 节点本地维护 API
curl http://127.0.0.1:9899/api/health
curl http://127.0.0.1:9899/api/node
```

## 重命名服务器

管理员可在 `/admin#servers` 为已配对节点重命名，离线节点也可修改。名称保存在 Hub，改名记录可在「操作记录」查看。

## 隐藏服务器

管理员在 `/admin#servers` 点击“隐藏服务器”或“取消隐藏”，在线和离线节点都可设置。Hub 保存该设置，并在操作记录中记为 `node.hide` 或 `node.unhide`。管理员仍能看到全部服务器，隐藏的服务器在 SSH 状态旁有“隐藏”气泡。

普通用户的服务器列表、在线数、总数和 SSH 选择框只包含可见服务器。已打开的页面会在下次自动刷新时更新，也可手动刷新。隐藏期间普通用户无法访问该服务器的详情或评论，取消隐藏后原有评论和历史记录仍保留。首页列表省略版本号，可在详情或管理页面查看。

隐藏不改变 SSH 监听、凭证或现有连接。需要中断连接并阻止通过该端口访问时，请使用“暂停节点转发”。

## 显卡快照与历史详情

服务器一览按总显卡数、CPU 核心数依次从多到少排列，采集失败或尚未上报的数量按 0 参与排序。可用卡数和总卡数以 `1/2` 这样的形式显示。在列表最右侧点击“详情”，可查看最新显卡快照与过去 30 天在线 / SSH 就绪记录。

节点在线期间首次采集后每 20 分钟用 `nvidia-smi` 采集一次快照。节点进程重启会重新采集首个快照。Hub 保存最新结果，离线或重启后仍能查看。采集失败会显示具体错误，下个周期重试。采集时间独立于心跳时间。悬停首页显卡数字可查看采集时间及过期提示。新快照随网页自动刷新更新。

每张卡按「Linux 用户 / 进程短名 / 显存用量」显示采样时显存占用最高的进程。节点从 `nvidia-smi -q -x` 返回的计算和图形进程中比较有效显存读数。空列表显示“无进程”。如果显示“进程信息不可用”，检查节点版本、驱动是否返回进程列表及显存用量。进程查询失败不影响显卡指标。

节点通过 `/proc/<pid>/status` 读取有效用户和进程短名。用户名无法解析时显示 UID，进程已退出或无权读取时显示“未知用户”，并尝试使用驱动提供的程序文件名。无需授予节点 root 权限。Hub 保存最近一次快照，登录用户可见，快照不含 PID、完整路径或命令行参数。

“可用”表示快照中利用率低于 20% 且显存占用低于 2 GiB 的卡。在线 / SSH 就绪历史每 2 分钟采样，以 UTC 日期汇总。点击日期可查看两种比例及采样次数。无采样时显示灰色。

节点每 2 分钟上报状态，管理页面、服务器一览和节点维护页每 2 分钟自动刷新节点状态。Hub 发现隧道断开或 5 分钟未收到有效上报时，将节点判为离线。

## 服务器评论

在“服务器一览”打开“详情”，显卡快照下方是该服务器的评论区。能看到这台服务器的用户均可阅读和发表纯文本评论，请勿填写密码或密钥。评论按发布时间倒序显示，随详情页每 2 分钟刷新，发布或删除后立即刷新。每条最多 500 个字符，每台最多 100 条，达到上限需先删除旧评论。作者可删除自己的评论，管理员可删除任意评论。

评论随 Hub 的 `hub.db` 备份。节点离线、重命名或暂停转发时评论保留，移除节点会同时删除其评论。发布和删除操作会记录操作者及节点、评论 ID，审计记录不含正文。

## 管理公告

管理员打开 `/admin#announcements`，填写标题与内容后发布；普通用户登录后的首页在服务器列表上方显示最新公告，较早公告可展开查看。首页约 5 秒同步一次，后台标签页恢复可见后继续同步。管理员可在已发布列表撤下公告，撤下需确认，发布与撤下记录在“操作记录”中。

公告是纯文本，不解析 HTML；支持正文换行。标题 1–100 个字符，正文 1–2000 个字符，最多保留 20 条，达到上限后需先撤下旧公告。公告保存在 hub 数据目录的 `hub.db` 中，更新保留，备份与恢复方式同账号和节点。日常发布/撤下不影响 SSH 转发，无需重启。

获取此功能只需更新 VPS 的 hub 到 v0.3.1 或更新版本；更新会重启 hub，需选择合适的维护时间，node 无需更新。

## 节点连接不上

使用域名 + Nginx 时先运行 `sudo nodebridge doctor --data-dir /var/lib/nodebridge/hub`。9443 是 HTTPS，Nginx 后端不能填写 HTTP；还需正确的 WebSocket Upgrade 头。配对指纹错误与域名证书续期的处理见 [Nginx 运维说明](NGINX.md)，包括将临时 :9443 地址切回域名 443、保留配对和 SSH 端口的方法。

查看节点维护页面或 `journalctl -u nodebridge-node`。确认 VPS 的控制台端口可从节点访问、系统时间正确、TLS 文件未被替换。网络断开时无需重新配置，节点会自动重试。

“节点凭证已撤销”说明控制台删除过该节点，或恢复了不同时间的 hub 数据备份；需要重新配对。

配对链接已过期/已使用时重新生成。若先在 hub 创建了节点但节点未能保存兑换结果，先移除那个离线节点，释放它的公网端口。

## 没有桌面，如何粘贴链接

在节点终端执行 `nodebridge pair`，粘贴链接并回车。也可提供文件：

```bash
umask 077
cat > /tmp/nodebridge-pair.txt
# 粘贴链接，然后 Ctrl-D
nodebridge pair --file /tmp/nodebridge-pair.txt
rm /tmp/nodebridge-pair.txt
```

维护端口自定义时用 `nodebridge pair --listen 127.0.0.1:端口`。维护 UI 不允许绑定公网地址；需要通过 LAN SSH 做本地端口转发，或直接使用节点 CLI。

## 控制台显示在线，但 SSH 未就绪

```bash
ss -lnt | rg ':22\b'
ssh 你的Linux用户名@127.0.0.1
```

检查 sshd、Linux 用户、密钥和配置中的 `ssh_port`。控制台账号不代替 Linux 账号。没有 `nvidia-smi` 时只是缺少 GPU 指标，不会影响 SSH。

如果控制台显示 SSH 就绪但外网连接不上，检查 VPS 防火墙和云安全组是否开放分配的公网端口。“就绪”表示内部数据流和本地 SSH 已可用，不证明客户端到 VPS 的网络路径允许访问。

## 修改配置

停服后修改对应目录 `config.json`，再启动。所有配置均为 JSON，不需要同时编辑多个 .env、FRP INI 和节点列表。

```bash
sudo systemctl stop nodebridge-hub
sudoedit /var/lib/nodebridge/hub/config.json
sudo systemctl start nodebridge-hub
```

hub 已分配端口在数据库中保存。缩小端口池不会改变已有节点端口。v0.4.0 可通过 `--reconfigure --init-only` 更新 Hub 公网地址及已配对节点的连接地址、TLS 模式，保留凭证与原 SSH 端口；完整步骤见 [Nginx 文档](NGINX.md)。旧配置的严格指纹校验保持不变；auto/system 模式允许经过正常 CA 校验的域名证书续期。

## 重新配对节点

先在 hub 管理界面移除旧节点。然后在节点执行：

```bash
sudo systemctl stop nodebridge-node
sudo rm /var/lib/nodebridge/node/config.json
sudo systemctl start nodebridge-node
nodebridge pair
```

这会重新生成默认节点配置，本地 SSH 自定义端口需在新的 `config.json` 中恢复。旧 Linux 用户、SSH 服务和用户文件不受影响。

## 备份与恢复

停止 hub 后备份整个 `/var/lib/nodebridge/hub/`，包括 `hub.db`、`config.json`、`tls.pem` 和 `tls.key`。节点备份 `/var/lib/nodebridge/node/config.json`。数据目录包含认证凭证与私钥，需要保护备份访问权限。

```bash
sudo systemctl stop nodebridge-hub
sudo tar -czf nodebridge-hub-backup.tar.gz -C /var/lib/nodebridge hub
sudo systemctl start nodebridge-hub
```

恢复后确保数据归属 `nodebridge:nodebridge`、目录 `0700`、配置/私钥/数据库 `0600`。丢失 hub 证书会导致依赖该指纹的节点验证失败；数据库和证书需一起恢复。经 Nginx 使用 CA 校验的节点还依赖有效的域名证书与完整信任链。

hub 重启时若原端口被其他服务占用，会保留端口记录并显示错误。停止占用该端口的服务，再重启 hub。不会偷偷把现有节点换到另一个端口。

## 更新与卸载

面板提示执行器未就绪时，先检查具体路径和监听器状态，见[更新目录权限排障](UPDATES.md#修复更新目录权限)。

v0.5.0 支持管理员在“版本更新”页检查版本和手动升级 Hub/节点。首次需两端运行新版安装脚本配置执行器。下载通过节点现有隧道中转，root 执行器独立验证 GitHub TLS 与 SHA-256；下载失败不重启，启动失败恢复旧二进制。操作步骤、日志与权限边界见 [面板升级运维](UPDATES.md)。

新版安装包执行同样的安装命令，会原子替换二进制并重启对应模式的服务，已有配置和数据库保留。首次管理员密码文件只存在于尚未修改初始密码的部署。

WebUI 随二进制一起更新。已安装用户重新执行 README 中对应模式的一键安装命令即可获取新版界面；升级后刷新浏览器。

联网安装使用 [最新 Release 安装脚本](https://github.com/johnfan12/NodeBridge/releases/latest/download/install.sh)，两种模式的命令见 README。默认下载最新版，可用 `NODEBRIDGE_RELEASE_BASE_URL` 固定版本或指定镜像。

## 暂停转发与完整停服

管理员在 VPS 的 `/admin` 管理页面“服务器”页签中展开“全局 SSH 转发设置”，可暂停全部节点。同一页签的服务器行提供单节点暂停操作。节点本机可在 `http://127.0.0.1:9899` 的连接状态中暂停。操作入口见 [README](../README.md#暂停与恢复-ssh-转发)。

暂停立即断开现有 SSH/传输，阻止新转发；管理连接、GPU 上报、配对、页面和原端口继续保留。VPS 全局、VPS 节点设置、节点本机三个开关独立，所有开关均恢复后才允许转发。hub 暂停存入 `hub.db`，node 暂停存入 `config.json` 的 `forwarding_paused`，重启/更新不会自动解除。在线历史继续采样，暂停期间 SSH 就绪统计为不可用。

需要连 Web 一起关闭时执行 `sudo systemctl stop nodebridge-hub` 或 `sudo systemctl stop nodebridge-node`；`start` 可恢复。要关闭开机启动，使用 `sudo systemctl disable --now nodebridge-node`（VPS 改成 `hub`）。

## 完整卸载

[README 的卸载命令](../README.md#卸载)下载 Release 的 `uninstall.sh`。脚本支持 `hub`、`node`、`all`；默认停止并禁用服务、移除 systemd 单元，保留数据。指定 `--purge` 才删除所选模式的数据目录，无法撤销。另一模式仍安装时保留共享二进制与系统账号；都卸载且数据都清除时移除共享程序和账号。

离线安装包：

```bash
sudo bash uninstall.sh node --purge
# VPS：sudo bash uninstall.sh hub --purge
# 本机两种模式：sudo bash uninstall.sh all --purge
```

卸载 node 后在 hub 控制台移除对应节点可撤销凭证、回收端口。卸载 hub 会中断所有 SSH 转发；清理数据后重装需重新创建账号并重新配对所有节点。卸载不会停止系统 sshd、修改防火墙或删除用户文件。手动部署的自定义进程、数据路径需自行清理。

## SSH 与服务转发分工

从 v0.3.0 起 NodeBridge 只提供 SSH；Overleaf/TCP 使用独立 PortBridge。两个项目分别更新、暂停和卸载，安装或卸载其中一个不操作另一个的服务与数据。迁移现有 v0.2.0 额外服务前，请按 [迁移说明](MIGRATION.md#overleaftcp-迁移到-portbridge)先验证 PortBridge，再升级 NodeBridge；升级后旧额外服务端口不再被 NodeBridge 监听。

## Overleaf 域名注册

检查 `systemctl status nodebridge-sites.socket` 和 `sudo nginx -t`。注册使用 Ubuntu/Debian 的 `/etc/nginx/conf.d/nodebridge-域名.conf` 和 Certbot webroot；保留 80 端口和 Certbot 自动续期定时器。申请失败时，已写入的 HTTP 验证站点可用于重试。节点端可通过 `curl -I http://127.0.0.1:80/` 检查本机服务。回环端口仅适用于受信任的 VPS 本机环境。永久卸载 Hub 前请撤下对应 Nginx 站点并重新加载，避免该域名继续指向已释放的端口。
