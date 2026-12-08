---
name: 滚动发布卡在 1/3
description: Deployment 滚动更新停在 1/3，就绪探针没通过；排查思路与结论
tags: [k8s, 发布]
---
# 滚动发布卡在 1/3

现象：`kubectl rollout status` 一直停在 1/3，新的 Pod 是 Running 但始终不是 Ready。

## 原因

就绪探针配成了 `/healthz`，而容器里这个路径返回 404，探针永远失败。
控制器认为新副本没有就绪，就不敢继续下线旧副本，滚动更新于是一直卡住。

## 处理

把探针换成真实的 `/metrics` 端口，再把 initialDelaySeconds 调到 10 秒，
让进程有时间把监听建起来。改完 rollout 一次通过。

留了一条记录在 [[notes/code-review-checklist]]。