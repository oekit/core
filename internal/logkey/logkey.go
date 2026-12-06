// Package logkey 提供本仓的结构化日志键名统一出口。
//
// Err 委托 logx.ErrKey 单源（core#269，2026-11-30 深挖审计）：此前的镜像
// 常量建立在「core 引 logx 即成环」的理由上——**该理由已失实**（实测
// logx/go.mod 零 oekit 依赖，core→logx 不成环），镜像退役为别名。保留本
// 包与 logkey.Err 名字：仓内 4 个消费点（config/tags.go、config/watcher.go、
// network/ip.go、lifecycle/manager.go）的引用面不变，「错误字段一律引
// logkey.Err、禁止手写字面量」的仓规不变（core#149：字段名分裂是检索
// 口径事故的来源），只是值的唯一事实源改为 logx。
//
// 生命周期: Experimental
package logkey

import "github.com/oekit/logx"

// Err 是结构化日志中错误字段的键名（"err"），单源 logx.ErrKey。
// 两矩阵的错误日志落同一 Loki/ES，字段名必须全矩阵一致。
const Err = logx.ErrKey
