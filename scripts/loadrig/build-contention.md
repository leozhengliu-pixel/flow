# 定位工作区构建排队

**先分清两种等待。** 测试任务何时拿到机器名额，查调度记录或 `heavy.sh` 队列。这里记录的是服务副本内，多个调用争用同一工作区构建槽的时间。报告只统计实际压测窗口，排除编译、启动、预热和收尾。

## 从报告找一次慢等待

用 [loadrig.sh](loadrig.sh) 的 `build` 构建带 `loadtest` 标签的服务和驱动。按既定场景启动副本后，用 `scripts/loadrig/loadrig.sh drive <label>` 压测，每轮取新标签。驱动在最后一次资源采样后从各副本的本机指标端口读取 `/build-slots`。在压测主目录的 `reports/` 找同名报告和副本日志。主目录由 `LOADRIG_HOME` 指定，默认值见脚本。

1. 打开 `<label>.md` 的 **Workspace build slots**。按副本编号和 PID 看采样状态，再找累计等待高的副本。表格按持有角色、阶段、等待角色分组，列出累计等待最高的五组。要找单次最长重叠，在 `<label>.json` 的 `buildContention.replicas[i].ranking` 全表按 `worstNs` 降序查。
2. 选一行，记下 `slot`、`ownerId` 和 `waitId`。三者对应组内最严重的一段重叠，发生在窗口开始后 `offsetNs`。例如持有者为 `comment`、阶段为 `full.projects`、等待者为 `document`，说明文档追平在等评论构建读取项目。若阶段是 `delta.install-wait`，持有者自己也在等待安装锁。
3. 在同一副本的 `trace.spans` 按 `slot` 和 `id` 找等待者的 `wait`、`waiting` 或 `canceled` 区间。把区间裁到 `buildContention.start` 和 `end` 之间，按时间查看同槽所有与它重叠的 `hold` 和 `active` 段。每段贡献为 `max(0, min(两段结束) - max(两段开始))`。一次等待可能跨多个持有者和阶段。原始时间为纳秒，Markdown 用毫秒。
4. 若有后台重载日志，在 `<label>.replica-<i>.log.gz` 用 `freshness reload` 和非零 `build_id` 关联同副本的构建 ID，核对 `build_wait_ms`、重试和回退。ID 仅在本次进程内有效，槽位清空后再使用会分配新编号。

## 判断证据能否对照

- `complete` 表示采集覆盖窗口。缺少 `buildContention`、`missing sample`、`PID mismatch` 或 `missing window` 时无法归因。遇到 `partial`，检查覆盖范围以及进程累计的 `trace.lost`（旧记录被覆盖）和 `trace.overflow`（活跃记录超限）。`ambiguous holds` 会跳过持有区间重叠的槽。缺样不能按零等待处理。
- `slotNs` 累加各槽占用，`waitNs` 累加并发等待，均可能超过窗口时长。`unattributedNs` 是未与持有阶段匹配的等待，可能包含交接间隙。`busy` 是立即失败次数。`clipped` 标出被窗口裁剪的段数。最长持有看 `longestHoldNs`，它对其他调用的影响看排名里的累计等待。
- 对照前后两轮的 `settings`，固定快照、拓扑、路由、并发、流数、请求组合、预热和测量时长。按角色和阶段比较等待，同看 `ops["project.update"]` 的成功数、超时、5xx、p95 和 p99，以及 `realtime.projectUpdate` 的事件匹配情况。请求减少或拒绝增加也能让排队缩短。时间重叠能定位阻塞阶段，具体原因还需同负载复测。
