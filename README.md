# baton

登记多个 Claude Code 账户，由 daemon 定时查询配额，用命令行查看。支持 macOS 和 Linux。

## 使用

先安装 Claude Code，再编译 `baton`（需要能访问 `github.com/wangzw/speed`）：

```bash
make build
```

登记账户有两种方式，可以混用。

**浏览器登录（推荐）。**`baton` 调用官方的 `claude auth login`，你在浏览器里授权：

```bash
baton login 主账户
```

能显示邮箱、组织、套餐和最晚到期时间，实际可能提前几天到期。使用不会延长登录，到期后重新执行同一条命令。

登录多个账户时，浏览器可能沿用上一个账户，授权前先确认页面上的账户，或使用无痕窗口。登录成功后会显示邮箱和组织；加上 `--email 邮箱` 时，登录成其他账户会被拒绝。没有浏览器的服务器上，把终端显示的链接拿到其他电脑打开，再按提示完成。

**填入 token。**在任意机器上用要登记的账户运行 `claude setup-token`，再把 token 交给 `baton`：

```bash
baton add 备用                            # 提示粘贴 token，输入不显示
baton add 备用 --token-file token.txt     # 或者从文件读取
```

登记后启动 daemon，查看配额：

```bash
baton daemon    # 前台运行，默认每 5 分钟查询一次
baton list
```

## 自动切换账户

```bash
baton enable     # 备份 Claude Code 现在的默认登录，开始使用最合适的账户
baton daemon     # 保持运行，由它决定何时切换
baton disable    # 停止切换，恢复原来的登录
```

照常运行 `claude` 即可。`baton` 替换的是 Claude Code 的默认登录，运行中的会话不用重启，macOS 上约 30 秒后改用新账户。会话历史、设置、插件和 MCP 服务器的登录都不变。

daemon 每次查询后检查当前账户，满足以下任一条件就切换：

- 5 小时用量达到 90%，或 7 天用量达到 95%。
- 登录已到期。
- 另一个账户的 7 天用量低 20 个百分点以上。用 `baton switch NAME` 指定的账户不受这一条影响。

目标是未达上限的账户里，“7 天剩余配额 ÷ 距重置的时间”最大的一个。没有合适的账户就不切换。只有 `baton login` 登录的账户参与，用 `setup-token` 的 token 添加的账户不参与。

需要知道的限制：

- 使用默认登录的所有 Claude Code 会话一起切换。设置了 `CLAUDE_CONFIG_DIR` 或 `CLAUDE_CODE_OAUTH_TOKEN` 的会话不受影响。
- 切换后提示词缓存大概率失效，长对话的下一条消息会多耗一些配额。
- 启用期间不要在 Claude Code 里执行 `/login` 或 `/logout`。`baton` 发现默认登录被换掉后会停止切换并报错，用 `baton enable` 重新开始，或用 `baton disable` 停用：新的登录会保留，登出的则恢复原来的登录。此时原来使用的账户需要用 `baton login` 重新登录。
- `/status` 显示的邮箱可能仍是原来的账户，以 `baton list` 中带 `*` 的为准。
- 凭据的存储格式没有官方文档，Claude Code 升级后可能变化。`baton` 遇到不认识的格式会停止切换。`go test ./internal/credential` 会用本机的 `claude` 检查。
- 自动轮换账户是否符合 Anthropic 的条款没有明确说法，只应使用你本人的账户。

## 命令

| 命令 | 作用 |
|---|---|
| `baton daemon` | 定时查询所有账户 |
| `baton login NAME` | 在浏览器中登录；账户不存在就登记，已存在就重新登录 |
| `baton add NAME` | 验证 token 并登记账户 |
| `baton enable` | 开始自动切换账户 |
| `baton disable` | 停止切换，恢复原来的登录 |
| `baton switch [NAME]` | 立即切换账户；不写名称就选最合适的 |
| `baton list` | 显示全部账户的配额 |
| `baton show NAME` | 显示单个账户的详情和最近错误 |
| `baton refresh [NAME]` | 立即查询，不需要 daemon |
| `baton set-token NAME` | 验证并更换 token，也可把登录账户改为使用 token |
| `baton remove NAME` | 删除账户；浏览器登录的账户同时登出 |

所有命令都支持 `--json`：

| 命令 | 标准输出 |
|---|---|
| `list`、不带名称的 `refresh` | `{"daemon_running": ..., "accounts": [...]}` |
| `login`、`add`、`set-token`、`show`、`refresh NAME` | 单个账户；`login` 的登录提示写到标准错误 |
| `remove` | `{"removed": "NAME"}` |
| `version` | `{"version": "..."}` |
| `daemon` | 无，日志以每行一个 JSON 对象写到标准错误 |

命令失败时退出码为 1，加了 `--json` 就向标准错误写 `{"error": "..."}`。`refresh` 有账户查询失败时，标准输出仍有完整结果，每个账户的 `status` 和 `error` 说明原因。命令行写错时退出码为 2，报错始终是普通文本。

选项也可以用环境变量设置：`BATON_HOME`、`BATON_CLAUDE`、`BATON_INTERVAL`、`BATON_TIMEOUT`。

## 查询方式

每次查询用账户的 token 或登录运行一次 `claude -p`，从输出的 `rate_limit_event` 里读取 5 小时和 7 天两个窗口。每次查询都是一次真实的模型请求，会消耗少量配额，所以间隔不能短于 5 分钟。

查询失败时保留上次的配额，5 分钟后重试，之后每次间隔加倍，最长 30 分钟；查询间隔设得比 30 分钟长时，最长为查询间隔。成功一次后恢复正常间隔。token 或登录失效的账户停止定时查询，更换 token、重新登录或手动 `refresh` 成功后恢复。窗口过了重置时间就不再显示旧的百分比，JSON 里的 `used_percentage` 为 `null`。

拿不到按模型的周配额。使用 token 的账户还拿不到邮箱、套餐和到期时间：名称由你填写，`baton` 无法核对它对应哪个账户，到期日按填入时间加一年估算。

## 数据与安全

数据放在 `~/.baton`，只有本人可以访问。token 加密后存入 `baton.db`，密钥在同目录的 `key` 文件里：只泄露数据库不会泄露 token，但能读取整个目录的人可以解密。备份时两个文件要一起备份，丢失 `key` 后只能重新登记账户。

`baton login` 的凭据存在 Claude Code 自己的位置：macOS 上是 Keychain，每个账户一个 `Claude Code-credentials-` 开头的条目；Linux 上是 `~/.baton/accounts/<目录>/config/.credentials.json`，明文，只有本人可以读取。启用自动切换后，当前账户的凭据移到 Claude Code 的默认位置，原来的登录另存一个条目。`baton` 不读写 Keychain 里的其他条目。凭据按目录路径存取，登记账户后不要移动或改名 `~/.baton`。不要用其他程序使用这些目录，否则可能互相挤掉登录。

Anthropic 的条款不允许开发者收集或保存 Claude.ai 凭据，使用前请自行评估账户风险。

## 开机自启

先编辑 `deploy/` 里的示例，填好 `baton` 和 `claude` 的绝对路径。需要代理时，也要在里面设置 `HTTPS_PROXY`，因为 daemon 读不到 shell 的配置。

macOS：

```bash
cp deploy/com.wangzw.baton.plist ~/Library/LaunchAgents/
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.wangzw.baton.plist
```

Linux：

```bash
mkdir -p ~/.config/systemd/user
cp deploy/baton.service ~/.config/systemd/user/
systemctl --user enable --now baton
loginctl enable-linger    # 退出登录后继续运行
```
