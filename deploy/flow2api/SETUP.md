# Flow 图片、视频和积分接入（默认关闭）

## 1. 准备独立的 Flow2API

在 Flow2API 仓库根目录先检查，再应用 [身份核对补丁](<connect-verified.patch>)。补丁不会由 AIStudio2API 自动应用。

```powershell
git apply --check D:/code/AIStudio2API/deploy/flow2api/connect-verified.patch
git apply D:/code/AIStudio2API/deploy/flow2api/connect-verified.patch
```

使用补丁后的 Flow2API，并在其管理端开启媒体缓存。已应用旧版补丁的实例需要更新到包含 `/api/tokens/credits-verified` 的新版补丁；不要在旧补丁上直接重复应用完整补丁。不要把 Flow2API 的管理端口或 `/tmp` 直接暴露在公网；单机使用回环地址，跨主机请使用受信 TLS 的私有地址。缓存地址须与 `FLOW2API_URL` 同源且使用相同的路径前缀（通常无需前缀），例如 `http://127.0.0.1:8000/tmp/<hash>.png`。不要配置公共 CDN 作为缓存地址。已有 Flow2API 实例可继续生成图片；未打补丁的实例无法从 AIStudio2API 安全连接账号。

## 2. 配置 AIStudio2API 启动进程

通过启动进程的环境或服务管理器传入以下设置；它们不是管理页面的可热更新配置。不要提交真实密钥，也不要将 Flow2API 管理密码当作公开接口的凭据。

| 环境变量 | 说明 |
| --- | --- |
| `FLOW2API_URL` | 例如 `http://127.0.0.1:8000`；未设置则关闭。非 IP 回环地址必须使用 HTTPS。 |
| `FLOW2API_KEY` | Flow2API 的业务 Key，只用于服务间生成请求。 |
| `FLOW2API_ADMIN_USERNAME`、`FLOW2API_ADMIN_PASSWORD` | Flow2API 管理账号，用于核对并连接浏览器登录态。 |
| `FLOW2API_ALLOWED_API_KEYS` | 用逗号分隔的 **AIStudio2API 客户端 Key**；还必须已存在于 `PROXY_API_KEY`。留空时只开放管理连接和余额刷新，不开放生成。 |
| `FLOW2API_CREDITS_INTERVAL` | 默认 `30m`，启动后先检查一次，之后按间隔轮询已连接账户。可设为 `1h` 等（最短 `1m`）；设为 `0` 停用定时检查。 |

Flow 与 Studio 的账号池、凭据和服务端配额独立管理。允许列表中的客户端 Key 获准使用整个 Flow2API 图片和视频池；AI Studio 的 Key 绑号规则不会筛选 Flow 池，`X-AIStudio-Account` 也不能选择 Flow 账号。不要把未获准使用 Flow 配额的 Key 加进允许列表。删除或停用 Studio 账号不会删除或停用 Flow2API 里的账号；请在 Flow2API 管理端单独维护。

## 3. 登录并生成

添加账号时，在原有浏览器登录窗口勾选「同时连接 Google Flow」（默认不勾选）。已有账号可在账户行选择「连接 Flow」。Studio 保存且核对后，同一浏览器会进入 Flow；如果 Flow 仍要求确认或选择账号，选用刚才登录的同一 Google 邮箱。Flow 失败时 Studio 账号仍保留。账户页显示最近一次成功查询的 Credits 和时间；连接时若拿到余额，也会显示。查询失败会保留上次值和时间，不会显示成 `0`。余额不是剩余图片或视频数量，也不能据此假定 Google 提供可相加的额度。

使用有权限的 AIStudio2API Key 向 `POST /v1/images/generations` 发送：

```json
{"model":"flow-nano-banana-2.1","prompt":"一枝蓝色小花的水彩插画","n":1,"quality":"low"}
```

Flow 图片路由仅支持非流式单张 1K 文生图，`background` 可省略或设为 `auto`、`opaque`。AI Studio 自带图片模型的透明背景和高分辨率能力不适用于 Flow；Flow 不接入图片编辑或聊天。

### 视频

用同一套 Flow 客户端 Key 调用 `POST /v1/videos`，内容类型为 `application/json`：

```json
{"model":"flow-veo-3.1-fast","prompt":"一枝蓝色小花在风中轻晃","size":"1280x720","seconds":"8"}
```

返回任务 ID。用**同一个 Key**调用 `GET /v1/videos/{id}` 查询；状态为 `completed` 后用 `GET /v1/videos/{id}/content` 下载 MP4。可用 `DELETE /v1/videos/{id}` 删除已结束的本地任务。首版只支持文生视频：`720x1280`（默认）或 `1280x720`，`4`、`6` 或 `8` 秒（默认）。Flow 任务不进入 Studio 的视频列表；请保留 ID。任务只存于网关内存，进程重启后不可查询，任务结束后最多保留 30 分钟。

网关只接受内联图片或 Flow2API 同源缓存，视频仅支持同源 MP4 缓存，不跟随跳转，不自动重试，也不回退 Studio。若 Flow2API 已生成但返回外链或缓存写入失败，网关会报错；先检查 Flow2API 的请求结果，不要直接重复提交。

## 离线验证

```powershell
go test ./internal/flow2api ./internal/camoufoxnative ./internal/api ./internal/app
```

网关和应用层测试需要先构建嵌入的 Web 页面，并按 [CI 原生库配置](<../../.github/actions/static-libraries/action.yml>) 准备 cgo、SpiderMonkey 和 libwebp。若只验证 Flow2API 客户端与浏览器登录流程，可先运行 `go test ./internal/flow2api ./internal/camoufoxnative`，这两个包不需要 cgo。

测试使用模拟响应和合成图片，不消耗真实额度；Flow2API [身份核对补丁](<connect-verified.patch>) 内附独立的 FastAPI/SQLite 测试。模拟通过不等于已确认真实 Flow 登录或生成可用。
