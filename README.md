# GamingPlatform

当前仓库还包含异步故事链接续的电话验收原型：故事按主题匹配，录音按顺序组成完整故事；单人测试可以显式选择复用自己的录音。游戏入口和录音归档在 [story-relay-mcp](https://github.com/Xiean730829/story-relay-mcp)。多设备身份、灵矽连续播放完成回执与真人电话体验仍需验收。后续各节中关于已有功能和开发阶段的说明保留为早期原声池设计记录，具体代码和[故事链设计](docs/design/story-relay-story-chain.md)为准。

灵矽语音游戏大厅的一楼平台。当前实现 **P0-1 游戏内原声池**：发布、检索、授权取用与撤回；另有一个 **设备网关**（`cmd/device-gateway`），用于确认盒子能否连我们的服务、能否上行音频、能否被我们推音频出声，并支持可选的**边说边传**（`-relay`）。场次、匹配、好友邀约与房型规则按 [平台开工设计](PLATFORM-DEVELOPMENT.md) 的开工顺序后续补齐。

## 范围与边界

| 项 | 本阶段 |
| --- | --- |
| 数据归属 | 音频字节放私有目录（正式阶段换私有对象存储）；索引、授权、撤回状态、本局已用记录放 SQLite |
| 可用状态 | 受理即写入 `pending`，音频副本可读且头部匹配声明格式后才变 `available`，只有可用条目参与检索 |
| 复用条件 | 房型给出 `game_id` / `game_version` / `kind` / `position` / `topic` / `tags`，池按条件过滤 |
| 可见范围 | `test_pool`（测试池）、`friends`（显式名单）、`owner`。好友关系本身在 P1 落地 |
| 取用条件 | 只在「想和人玩但匹配不到」或「主动选历史伙伴」时调用；检索排除本人、本局来源、本局已用、过期与无权接收 |
| 身份 | `owner_id` / `recipient_id` 由接入层从可信会话注入，**不得取自模型参数**。本阶段由调用方显式传入，仅用于测试范围 |
| 播放复核 | 取用签发短时凭据（默认 5 分钟，上限 15 分钟），播放前按凭据复核授权、有效期与素材状态；撤回后已签发凭据立即作废 |

音频格式：正式口径为单声道 Opus，本地测试用 16 kHz 单声道 16 位 WAV/PCM。

## 目录

```text
cmd/gaming-platform/     服务入口（HTTP 监听、SQLite 与音频目录装配）
cmd/device-gateway/      设备网关最小验证（复刻设备 WS 协议：握手、上行音频、下行推流）
cmd/device-sim/          设备模拟器（没有真盒子时跑通整条链路）
internal/pool/           原声池：模型、SQLite 索引、发布/检索/取用/撤回
internal/media/          私有音频副本：写入、可读性校验、时长估算、打开供播放
internal/api/            平台内部 HTTP 接口与统一响应
internal/gateway/        设备网关：协议、连接生命周期、推流与录音落盘
docs/device-gateway.md   设备网关的验收步骤、排错顺序与已知边界
```

## 运行

```sh
go run ./cmd/gaming-platform -http 127.0.0.1:18788 -data ./data
```

首次启动会在 `./data` 下建 `index.db`（WAL）与 `objects/`。服务重启后索引与音频仍可用。

## 接口

统一响应 `{code, msg, reqid, data}`，HTTP 状态固定 200。`code` 约定：`0` 成功、`40001` 参数非法、`40401` 不存在、`40901` 暂不可用、`40301` 无权限、`41001` 已过期、`50000` 内部错误。

| 方法与路径 | 输入 | 结果 |
| --- | --- | --- |
| `POST /v1/voice/publish` | `request_id`、`game_id`、`owner_id`、`audio_path`（服务端可读文件）及来源、条件、可见范围 | `clip`、`existed`。同一 `request_id` 重试返回同一条；存储失败保持 `pending`，可原样重试 |
| `POST /v1/voice/search` | `game_id`、`match_id`、`recipient_id` 与房型条件；`pick` 只取一条 | 随机排序的 `candidates`，含播报用 `notice`，不含私有对象引用 |
| `POST /v1/voice/resolve` | `request_id`、`clip_id`、`match_id`、`recipient_id`、`turn_id` | `grant`（含 `object_ref`、`duration_ms`、`expires_at`）；同 `request_id` 幂等，同局重复使用不同请求会被拒绝 |
| `GET /v1/voice/audio/{grant_id}` | 凭据 | 音频字节流；凭据过期、作废或素材撤回时返回错误码 |
| `POST /v1/voice/revoke` | `clip_id` | 撤回后的 `clip`；后续检索与取用被拒，已签发凭据作废 |
| `GET /v1/voice/clips/{clip_id}` | 条目 ID | 诊断用条目详情 |
| `GET /healthz` | — | 存活检查 |

## P0-1 验收

```sh
# 1. 发布一条合格样本（A 的原局结束后）
curl -X POST http://127.0.0.1:18788/v1/voice/publish -H 'Content-Type: application/json' \
  -d '{"request_id":"pub-1","game_id":"story-relay","owner_id":"kid-a","owner_name":"小A",
       "topic":"森林冒险","position":"middle","tags":["回答树洞"],"source_match_id":"match-a",
       "audio_path":"C:/tmp/line.wav"}'

# 2. 另一局检索（B 作为接收者）
curl -X POST http://127.0.0.1:18788/v1/voice/search -H 'Content-Type: application/json' \
  -d '{"game_id":"story-relay","match_id":"match-b","recipient_id":"kid-b",
       "topic":"森林冒险","tags":["回答树洞"],"pick":true}'

# 3. 取用并按凭据取音频
curl -X POST http://127.0.0.1:18788/v1/voice/resolve -H 'Content-Type: application/json' \
  -d '{"request_id":"use-1","clip_id":"<clip_id>","match_id":"match-b","recipient_id":"kid-b","turn_id":"turn-2"}'
curl -o play.wav http://127.0.0.1:18788/v1/voice/audio/<grant_id>
```

`internal/pool/pool_test.go` 与 `internal/api/server_test.go` 覆盖以下可判定结果：

- 原局结束后，另一局按条件找到授权原声；重启服务后仍可查到。
- 同主题但位置/标签不符、名单外接收者、过期素材、本人原声、本局来源、本局已用素材都被排除。
- 合格候选随机取用；空池返回空候选。
- 同一 `request_id` 的发布与取用幂等；同局重复使用不同请求被拒绝。
- 撤回后检索与取用被拒，已签发凭据作废；凭据过期后播放被拒。
- 音频不可读时条目保持 `pending`，补写文件后用同一 `request_id` 重试转为可用。

## 设备网关（连通性验证与边说边传）

回答四个问题：盒子能否连上我们、我们能否收到盒子的音频、我们推音频盒子能否出声、A 说的时候 B 能否同时听到。加 `-relay` 后开启边说边传（上行帧实时复制给其他在线设备）。不含房间与玩法规则，细节见 [设备网关说明](docs/device-gateway.md)。

```sh
# 网关（接真机时用 -addr 0.0.0.0:18770）
go run ./cmd/device-gateway -addr 127.0.0.1:18770 -record-dir ./data/captures

# 没有真盒子时用模拟器跑一遍：握手 → 上行 25 帧 → 回环播放
go run ./cmd/device-sim -url ws://127.0.0.1:18770 -device sim-01 -frames 25 -loop

# 两台模拟设备验证边说边传：B 只听，A 说 25 帧
go run ./cmd/device-gateway -addr 127.0.0.1:18770 -relay
go run ./cmd/device-sim -url ws://127.0.0.1:18770 -device box-b -frames 0 -listen 12s
go run ./cmd/device-sim -url ws://127.0.0.1:18770 -device box-a -frames 25
```

真机验收：在灵矽管理端把测试盒子的 `DebugWebsocketURL` 指向 `ws://<本机IP>:18770`，盒子重连后对 `POST /api/say?device=<id>` 触发回环，**听到原声才算通过**。

音频不做转码：上行原样留存，下行原样推送（回环或转发），格式天然匹配。转发要求两端协商参数一致，不一致时不转发；也不支持混音与重采样。

## 尚未做的

- P0-2 通用场次与半双工交棒：`match_id` / `seat_id` / `turn_id` / `revision`、动作去重、媒体回执。
- P0-3 大厅匹配与三路接入：三分钟匹配、中途加入、历史伙伴入口。
- P1 好友关系与邀约；正式私有对象存储、Opus 转码与留存期限（对应设计稿 Q1）。
- 灵矽媒体适配器联调：真机定向下行、停播、实际播完回执（对应设计稿 G1/G2）。
