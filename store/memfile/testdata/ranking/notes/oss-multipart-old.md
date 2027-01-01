---
name: 大文件上传（旧方案）
description: 早期整文件重传方案，已废弃；分片与断点都还没做
tags: [存储]
status: superseded
superseded_by: notes/object-storage-upload.md
---
# 大文件上传（旧方案）

最早的做法是一次性把整文件 POST 上去，网络一抖就从头再来，
既没有分片，也没有断点，更没有校验。

后来换成了分片方案，这份记录只留作对照，见 [[notes/object-storage-upload]]。