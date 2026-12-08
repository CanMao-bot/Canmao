---
name: SQLite 预写日志下的写入阻塞
description: WAL 模式写入锁等待与读快照；busy_timeout 太短导致的假死
tags: [sqlite, 数据库]
---
# 事务提交后仍然阻塞三秒

压测时单条 INSERT 明明只有一行，却要等三秒才返回，重试也没有用。

## 定位

`checkpoint` 追不上 WAL 的增长，日志文件一直不收缩；
`busy_timeout` 又只设了 100ms，拿不到写权限就直接失败，上层看到的就是“假死”。

## 处理

调长超时，把 checkpoint 阈值降到 1000 页，并在夜间做一次主动合并。
读写快照的语义没变，只是减少了争抢。

另见 [[notes/db-connection-pool]]。