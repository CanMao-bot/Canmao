# TASK-A2b（A2a 完成后再做）：按钮结构 + msg_seq + 错误码表

先读 `AGENTS.md` 与 `docs/qq-realdevice-probe.md` §1/§5。

1. 按钮结构统一成 `keyboard.content.row_btns[].btns[]`
   实测 `rows/buttons` → `400 40011000 请求数据异常`；`row_btns/btns` → `200`。
   测试必须断言序列化后的**键名**。
2. `msg_seq` 按 `msg_id` 维度从 1 严格递增；`40054005 消息被去重，请检查请求msgseq` **不得重试**。
   需要并发取号测试（无重复）+ seq 状态回收策略说明。
3. 错误码表补 5 条并标注可否重试：`40011000`、`40054005`、`11253`、`40034105`、`40093002`、
   另加本轮新实测到的 `40093007`（富媒体文件下载失败）、`40034030`（content 为空）、`40034127`（无 markdown 模板权限）。
禁止真连 QQ；一个 commit；不许 push；报告 `docs/A2b-REPORT.md`。
