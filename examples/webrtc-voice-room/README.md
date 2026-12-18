# 多人语音房

两个或更多浏览器可以创建、加入同一个语音房并互相通话。服务端通过 [WebRTC SFU](../../pkg/media/webrtc/sfu) 转发音频，通过 [WebSocket](../../pkg/transport/ws) 传递信令和成员快照。

## 运行

```bash
go run ./examples/webrtc-voice-room
```

1. 打开 <http://localhost:8080/>，点击「创建房间」并授权麦克风。
2. 在第二个浏览器或标签页打开「邀请链接」，点击「加入房间」并授权麦克风。双方应能看到相同的成员列表。收到音频后，可以在对应成员一行播放或静音。用耳机可以避免同机测试时产生回声。
3. 关闭一个访客标签页，在 30 秒内用同一浏览器重新打开房间并点击「加入房间」。另一个浏览器会先看到该成员「等待重连」，恢复后应看到同一个成员重新在线。
4. 房主点击「关闭房间」。所有成员收到关房通知，邀请链接随即失效。访客可以先点击「离开房间」，立即从列表移除自己。

## 会话和信令

- `POST /api/rooms` 创建房间，返回 `roomId` 和房主私有的 `token`。邀请链接只包含房间号。
- `GET /ws/{room}` 接收第一条 `{"event":"join","token":""}`。空凭证会创建访客会话，已有会话使用原凭证恢复。服务端在 `welcome` 中返回稳定成员 ID、私有凭证及当前成员快照。
- 每次成员变化时，`room.snapshot` 推送最新的完整名单。在线成员的 `streamId` 对应 WebRTC 转发的 `MediaStream.id`，用来把音轨挂到所属成员。浏览器自动重连会取得新快照并重新协商音频。
- 浏览器会保存访客和房主的会话凭证。支持 Web Locks 的浏览器可以在同一地址重开页面后恢复空闲会话，并允许多个标签页独立进房。主动离开、关房或凭证过期会清理相应凭证。
- 访客断线后有 30 秒恢复窗口，到期从名单移除。房主断线超过 30 秒会关房。每条媒体连接有独立的 SFU ID，会话代际校验防止旧连接或旧任务影响重连后的会话。
- 客户端每条连接只发一次初始 `offer`。后续加轨、删轨和 ICE 重启都由 SFU 发起重协商，客户端返回 `answer`。ICE 候选通过同一条 WebSocket 双向传递。

## 弱网接入和恢复

- WebSocket 接入和首次媒体连接分别有超时。语音曾经连通时，短暂失联先留 2 秒给 ICE 自行恢复。信令还可用时，浏览器发送 `ice.restart`，SFU 等正在进行的协商完成后发出带新 ICE 凭证的 offer。10 秒内未恢复、或信令已断开时，客户端带原会话凭证重连，并对退避加入随机抖动。
- 配置浏览器 TURN 后，服务端在入房成功后签发临时凭证，在 ICE 重启前刷新。浏览器只收到临时用户名和密码。凭证有效期应覆盖预期连续通话时长，部署时应给客户端配置 UDP 和 TURN/TLS，并验证两条路径。

| 环境变量 | 值 |
|---|---|
| `VOICE_ROOM_BROWSER_ICE_URLS` | 逗号分隔的 STUN/TURN URI，例如 `turn:turn.example.com:3478?transport=udp,turns:turn.example.com:443?transport=tcp` |
| `VOICE_ROOM_TURN_SECRET` | 与 coturn 的 `use-auth-secret` / `static-auth-secret` 配套的共享密钥，由部署环境注入 |
| `VOICE_ROOM_TURN_TTL` | 临时凭证有效期，默认 `24h` |
| `VOICE_ROOM_SFU_ICE_SERVERS` | 可选，SFU 私用的 Pion ICE 配置 JSON 数组，例如 `[{"urls":["stun:stun.example.com:3478"]}]` |
| `VOICE_ROOM_ICE_UDP_ADDR` | 可选，SFU 复用的 UDP 监听地址，例如 `0.0.0.0:8443` |
| `VOICE_ROOM_ICE_PUBLIC_IP` | SFU 在一对一 NAT 后可配置映射的外部 IP。与 UDP 监听地址配套，外部应转发同一 UDP 端口 |
| `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` | 可选，启用语音质量采样及 OTLP/HTTP 导出，例如 `https://collector.example.com/v1/metrics`，也支持标准全局 OTLP endpoint |

浏览器每约 5 秒采集一次连接 RTT、入站音频抖动、区间丢包率、抖动缓冲平均等待和丢包掩盖比例。可以在 `voice_room.network.*` 和 `voice_room.audio.*` 按 `network.path` 查看直连和中继的分布。字段只在浏览器提供对应数据时上报。`voice_room.media.*` 记录信令入房数、ICE 重启请求数，以及浏览器确认连接或恢复的耗时。

## 部署和验收

远程浏览器需要 HTTPS/WSS。创建和加入接口使用示例的邀请模式，公开部署应在入口接入身份校验和限流，并在 TURN 配置分配额度。示例通过 [delayqueue](../../pkg/orchestration/delayqueue) 清理单进程内存里的房间。多副本部署应把同一房间的 WebSocket 定向至承载该房间的 SFU。当前进程退出后需要重建该实例的房间，跨区同房的媒体转发和故障迁移需要单独部署或实现。

本机的 `go test -race ./pkg/media/webrtc/... ./examples/webrtc-voice-room` 覆盖双向 RTP、原会话 ICE 重启、TCP TURN 和会话生命周期。上线验收应再按地区和网络类型验证 Wi‑Fi/蜂窝切换、连续丢包、UDP 封锁后的 TURN/TLS、跨区域 RTT 和目标并发。记录入房成功率、首段音频耗时、恢复耗时和断音比例，并用目标用户的跨区实测分布确定上线阈值。
