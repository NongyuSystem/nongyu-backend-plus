// Package secondclass 实现学校二课（PU / 川农定制版）读/写域接入。
//
// 只依赖父包 internal/school 与 internal/platform 接口，不引入 HTTPDoer 或任何出站能力
// （规格 §2：后端对二课零出站、零凭据）。
// 盲区（规格 §3.4「须原样进实现与文档」，逐字保留、不得弱化）：
// 后端对二课全部请求无观测能力，不代发、不转发、不缓存其响应，无法限流、无法记审计、无法判定失败原因；不得声称已限流或已审计。
package secondclass
