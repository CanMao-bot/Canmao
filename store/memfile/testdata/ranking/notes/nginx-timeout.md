---
name: Nginx 上游超时
description: 502 排查，等待上游响应超时；不是连接池问题
tags: [nginx, 排障]
---
# Nginx 上游超时

网关偶发 502，日志里是 `upstream timed out while reading response header`。

## 结论

上游的慢查询把工作进程占满，网关等不到响应头就断开。
`proxy_read_timeout` 默认 60 秒，业务实际要 90 秒。

放宽超时只能止血，根因还是慢查询本身。
和连接池无关：池子里的连接是够的，只是每个都卡在等结果。