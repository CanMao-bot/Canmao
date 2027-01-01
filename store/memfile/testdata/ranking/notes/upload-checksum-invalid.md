---
name: 上传校验顺序（有误）
description: 这条记录写错了，保留作反例
tags: [记录]
status: invalid
---
# 上传校验顺序（有误）

当时记的结论是把 SHA256 放在 CRC32 前面先算整文件，再去对分片。
后来发现顺序反了，而且这种算法对断点续传没有意义，整条作废。

正确版本见 [[notes/object-storage-upload]]。