// Package jiaowu 是「学校」业务域下的教务子域。
//
// 只依赖父包 internal/school 与 internal/platform 的接口，不依赖 app/server/config 或其他业务子域。
// 逻辑目标由 school.Resolve 白名单把守，非白名单目标在入口处以 CodeTargetDenied 拒绝。
package jiaowu
