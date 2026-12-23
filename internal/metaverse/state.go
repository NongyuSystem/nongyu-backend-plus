package metaverse

import (
	"math"
	"time"
)

// allowedTransitions 是服务端权威状态机的合法转移表。
var allowedTransitions = map[EntityState]map[EntityState]bool{
	StateIdle: {
		StateIdle:         true,
		StateWalking:      true,
		StateRunning:      true,
		StateSitting:      true,
		StateEmoting:      true,
		StateReconnecting: true,
	},
	StateWalking: {
		StateWalking:      true,
		StateIdle:         true,
		StateRunning:      true,
		StateReconnecting: true,
	},
	StateRunning: {
		StateRunning:      true,
		StateWalking:      true,
		StateIdle:         true,
		StateReconnecting: true,
	},
	StateSitting: {
		StateSitting:      true,
		StateIdle:         true,
		StateReconnecting: true,
	},
	StateEmoting: {
		StateEmoting:      true,
		StateIdle:         true,
		StateWalking:      true,
		StateReconnecting: true,
	},
	StateReconnecting: {
		StateReconnecting: true,
		StateIdle:         true,
	},
}

// CanTransition 判断状态转移是否合法。
func CanTransition(from, to EntityState) bool {
	next, ok := allowedTransitions[from]
	if !ok {
		return false
	}
	return next[to]
}

// IsValidState 判断是否为已知实体状态。
func IsValidState(s EntityState) bool {
	_, ok := allowedTransitions[s]
	return ok
}

// distance3D 计算两点欧氏距离。
func distance3D(a, b Vec3) float64 {
	dx := a[0] - b[0]
	dy := a[1] - b[1]
	dz := a[2] - b[2]
	return math.Sqrt(dx*dx + dy*dy + dz*dz)
}

// isFiniteVec3 检查坐标是否不含 NaN/Inf。
func isFiniteVec3(v Vec3) bool {
	return !math.IsNaN(v[0]) && !math.IsInf(v[0], 0) &&
		!math.IsNaN(v[1]) && !math.IsInf(v[1], 0) &&
		!math.IsNaN(v[2]) && !math.IsInf(v[2], 0)
}

// validateMoveSpeed 反作弊基础速率校验：在时间差 dt 内允许一定网络抖动余量。
func validateMoveSpeed(from, to Vec3, lastAt, now time.Time, maxSpeed float64) bool {
	if maxSpeed <= 0 {
		return true
	}
	dt := now.Sub(lastAt).Seconds()
	if dt < 0.1 {
		dt = 0.1 // 至少按一个 10Hz tick 窗口估算，避免进房首包或弱网合包误判
	}
	if dt > 2.0 {
		dt = 2.0 // 长时间静止后首包限制最大单步位移
	}
	// 允许 1.5 倍缓冲以容忍弱网合包。
	maxDist := maxSpeed * dt * 1.5
	return distance3D(from, to) <= maxDist
}
