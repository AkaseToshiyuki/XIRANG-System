# 原生发布包

[English](README.md) | [简体中文](README.zh-CN.md)

在仓库根目录执行 `make web-install` 和 `make package-native VERSION=1.7.0`。在 `dist` 中按 AMD64 或 ARM64 选择 Linux 压缩包。包中含服务、命令行、MPI 适配器、控制台、手册和第三方许可。自行构建仅产生摘要，不会获得官方签名。使用可信摘要在隔离目录预装。参见[安装与升级](../../docs/user/LIFECYCLE.zh-CN.md)。
