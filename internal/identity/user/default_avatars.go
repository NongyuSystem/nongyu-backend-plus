package user

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"sync"

	"nongyu-backend-plus/internal/platform"
)

const (
	// DefaultAvatarCount 是内置默认卡通简约头像的张数（1..4）。
	DefaultAvatarCount = 4

	// DefaultAvatarKeyPrefix 是默认头像在 MinIO / ObjectStore 中的对象键前缀。
	DefaultAvatarKeyPrefix = "avatars/default/"

	// DefaultAvatarPathPrefix 是默认头像对外暴露的后端代理路径前缀。
	DefaultAvatarPathPrefix = "/identity/avatars/default/"
)

// DefaultAvatarIndex 根据 userID 稳定映射到 1..DefaultAvatarCount。
func DefaultAvatarIndex(userID int64) int {
	if userID < 0 {
		userID = -userID
	}
	return int(userID%DefaultAvatarCount) + 1
}

// DefaultAvatarURL 返回指定用户的默认头像相对 URL（如 "/identity/avatars/default/3.png"）。
func DefaultAvatarURL(userID int64) string {
	return fmt.Sprintf("%s%d.png", DefaultAvatarPathPrefix, DefaultAvatarIndex(userID))
}

// ResolveAvatarURL 返回非空头像地址；若 candidate 为空，则自动兜底为该用户的默认头像 URL。
func ResolveAvatarURL(userID int64, candidate string) string {
	if trimmed := trimSpace(candidate); trimmed != "" {
		return trimmed
	}
	return DefaultAvatarURL(userID)
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}

// DefaultAvatarObjectKey 返回第 idx（1..4）张默认头像在 MinIO 中的 key。
func DefaultAvatarObjectKey(idx int) (string, bool) {
	if idx < 1 || idx > DefaultAvatarCount {
		return "", false
	}
	return fmt.Sprintf("%s%d.png", DefaultAvatarKeyPrefix, idx), true
}

var (
	presetOnce sync.Once
	presetPNGs [DefaultAvatarCount][]byte
)

// PresetAvatarPNG 返回第 idx（1..4）张内置卡通简约萌宠 PNG 字节。
func PresetAvatarPNG(idx int) ([]byte, bool) {
	if idx < 1 || idx > DefaultAvatarCount {
		return nil, false
	}
	presetOnce.Do(func() {
		for i := 1; i <= DefaultAvatarCount; i++ {
			presetPNGs[i-1] = renderCartoonAvatarPNG(i, 256)
		}
	})
	return presetPNGs[idx-1], true
}

// SeedDefaultAvatars 确保 4 张默认卡通头像已写入对象存储（MinIO）。
// 若对象已存在则跳过，不存在则 Put 写入。
func (s *Service) SeedDefaultAvatars(ctx context.Context) error {
	if s.objectStore == nil {
		return nil
	}
	for idx := 1; idx <= DefaultAvatarCount; idx++ {
		key, _ := DefaultAvatarObjectKey(idx)
		if _, err := s.objectStore.Stat(ctx, key); err == nil {
			continue
		}
		data, _ := PresetAvatarPNG(idx)
		_, err := s.objectStore.Put(ctx, key, bytes.NewReader(data), int64(len(data)), "image/png")
		if err != nil {
			return fmt.Errorf("写入默认头像 %s 失败: %w", key, err)
		}
	}
	return nil
}

// GetDefaultAvatar 从对象存储（MinIO）读取第 idx（1..4）张默认头像字节流；
// 若未配置对象存储或对象缺失，自动回落到内存生成的 PNG 并尝试回填对象存储。
func (s *Service) GetDefaultAvatar(ctx context.Context, idx int) ([]byte, error) {
	key, ok := DefaultAvatarObjectKey(idx)
	if !ok {
		return nil, platform.ErrObjectNotFound
	}
	if s.objectStore != nil {
		rc, err := s.objectStore.Get(ctx, key)
		if err == nil {
			defer rc.Close()
			if b, rerr := io.ReadAll(rc); rerr == nil && len(b) > 0 {
				return b, nil
			}
		}
	}
	data, ok := PresetAvatarPNG(idx)
	if !ok {
		return nil, platform.ErrObjectNotFound
	}
	if s.objectStore != nil {
		_, _ = s.objectStore.Put(ctx, key, bytes.NewReader(data), int64(len(data)), "image/png")
	}
	return data, nil
}

// ---------- 纯 Go 抗锯齿矢量渲染器：生成 256x256 扁平卡通简约萌宠 PNG ----------

type canvas2D struct {
	img *image.NRGBA
	w   float64
	h   float64
}

func newCanvas2D(size int) *canvas2D {
	return &canvas2D{
		img: image.NewNRGBA(image.Rect(0, 0, size, size)),
		w:   float64(size),
		h:   float64(size),
	}
}

func (c *canvas2D) blendPixel(x, y int, col color.NRGBA, cov float64) {
	if cov <= 0 {
		return
	}
	if cov > 1 {
		cov = 1
	}
	a := (float64(col.A) / 255.0) * cov
	if a <= 0 {
		return
	}
	dst := c.img.NRGBAAt(x, y)
	da := float64(dst.A) / 255.0
	outA := a + da*(1-a)
	if outA <= 0 {
		return
	}
	outR := (float64(col.R)*a + float64(dst.R)*da*(1-a)) / outA
	outG := (float64(col.G)*a + float64(dst.G)*da*(1-a)) / outA
	outB := (float64(col.B)*a + float64(dst.B)*da*(1-a)) / outA
	c.img.SetNRGBA(x, y, color.NRGBA{
		R: uint8(math.Round(outR)),
		G: uint8(math.Round(outG)),
		B: uint8(math.Round(outB)),
		A: uint8(math.Round(outA * 255.0)),
	})
}

func (c *canvas2D) fillSDF(sdf func(px, py float64) float64, col color.NRGBA) {
	b := c.img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		py := float64(y) + 0.5
		for x := b.Min.X; x < b.Max.X; x++ {
			px := float64(x) + 0.5
			d := sdf(px, py)
			if d < 0.75 {
				cov := 0.5 - d/1.5
				c.blendPixel(x, y, col, cov)
			}
		}
	}
}

func (c *canvas2D) fillCircle(cx, cy, r float64, col color.NRGBA) {
	c.fillSDF(func(px, py float64) float64 {
		return math.Hypot(px-cx, py-cy) - r
	}, col)
}

func (c *canvas2D) fillEllipse(cx, cy, rx, ry float64, col color.NRGBA) {
	c.fillSDF(func(px, py float64) float64 {
		nx := (px - cx) / rx
		ny := (py - cy) / ry
		return (math.Hypot(nx, ny) - 1.0) * math.Min(rx, ry)
	}, col)
}

func (c *canvas2D) fillRoundRect(cx, cy, halfW, halfH, cornerR float64, col color.NRGBA) {
	c.fillSDF(func(px, py float64) float64 {
		qx := math.Abs(px-cx) - (halfW - cornerR)
		qy := math.Abs(py-cy) - (halfH - cornerR)
		ox := math.Max(qx, 0)
		oy := math.Max(qy, 0)
		return math.Hypot(ox, oy) + math.Min(math.Max(qx, qy), 0) - cornerR
	}, col)
}

func (c *canvas2D) fillTriangle(x1, y1, x2, y2, x3, y3 float64, col color.NRGBA) {
	c.fillSDF(func(px, py float64) float64 {
		d1 := segDist(px, py, x1, y1, x2, y2)
		d2 := segDist(px, py, x2, y2, x3, y3)
		d3 := segDist(px, py, x3, y3, x1, y1)
		d := math.Min(d1, math.Min(d2, d3))
		s1 := (x2-x1)*(py-y1) - (y2-y1)*(px-x1)
		s2 := (x3-x2)*(py-y2) - (y3-y2)*(px-x2)
		s3 := (x1-x3)*(py-y3) - (y1-y3)*(px-x3)
		inside := (s1 >= 0 && s2 >= 0 && s3 >= 0) || (s1 <= 0 && s2 <= 0 && s3 <= 0)
		if inside {
			return -d
		}
		return d
	}, col)
}

func (c *canvas2D) strokeSegment(x1, y1, x2, y2, halfThickness float64, col color.NRGBA) {
	c.fillSDF(func(px, py float64) float64 {
		return segDist(px, py, x1, y1, x2, y2) - halfThickness
	}, col)
}

func (c *canvas2D) strokeSmileArc(cx, cy, r, halfThickness float64, col color.NRGBA) {
	c.fillSDF(func(px, py float64) float64 {
		if py < cy {
			dLeft := math.Hypot(px-(cx-r), py-cy)
			dRight := math.Hypot(px-(cx+r), py-cy)
			return math.Min(dLeft, dRight) - halfThickness
		}
		return math.Abs(math.Hypot(px-cx, py-cy)-r) - halfThickness
	}, col)
}

func segDist(px, py, ax, ay, bx, by float64) float64 {
	vx, vy := bx-ax, by-ay
	wx, wy := px-ax, py-ay
	l2 := vx*vx + vy*vy
	t := 0.0
	if l2 > 0 {
		t = (wx*vx + wy*vy) / l2
		if t < 0 {
			t = 0
		} else if t > 1 {
			t = 1
		}
	}
	projX := ax + t*vx
	projY := ay + t*vy
	return math.Hypot(px-projX, py-projY)
}

func renderCartoonAvatarPNG(idx int, size int) []byte {
	cv := newCanvas2D(size)
	s := float64(size)
	cx, cy := s*0.5, s*0.5
	r := s * 0.5

	switch idx {
	case 1:
		// 1: 薄荷绿底 · 暖阳小柴犬
		cv.fillCircle(cx, cy, r*1.5, color.NRGBA{0xDD, 0xF3, 0xE8, 0xFF})
		cv.fillCircle(cx+r*0.46, cy-r*0.44, r*0.24, color.NRGBA{0xFF, 0xF0, 0xB8, 0xE0})
		furOrange := color.NRGBA{0xF2, 0x9B, 0x38, 0xFF}
		furCream := color.NRGBA{0xFF, 0xF8, 0xEC, 0xFF}
		earInner := color.NRGBA{0xF7, 0xC5, 0x9F, 0xFF}
		darkInk := color.NRGBA{0x3A, 0x2A, 0x22, 0xFF}
		blush := color.NRGBA{0xF7, 0x94, 0x89, 0xD8}

		for _, dir := range []float64{-1, 1} {
			cv.fillTriangle(cx+dir*r*0.20, cy-r*0.28, cx+dir*r*0.56, cy-r*0.74, cx+dir*r*0.64, cy-r*0.10, furOrange)
			cv.fillTriangle(cx+dir*r*0.28, cy-r*0.28, cx+dir*r*0.52, cy-r*0.58, cx+dir*r*0.55, cy-r*0.18, earInner)
		}
		cv.fillCircle(cx, cy+r*0.86, r*0.62, furOrange)
		cv.fillCircle(cx, cy+r*0.90, r*0.40, furCream)
		cv.fillRoundRect(cx, cy+r*0.09, r*0.62, r*0.53, r*0.50, furOrange)
		cv.fillCircle(cx-r*0.22, cy+r*0.22, r*0.34, furCream)
		cv.fillCircle(cx+r*0.22, cy+r*0.22, r*0.34, furCream)
		cv.fillCircle(cx, cy+r*0.26, r*0.32, furCream)
		cv.fillEllipse(cx-r*0.24, cy-r*0.20, r*0.08, r*0.045, furCream)
		cv.fillEllipse(cx+r*0.24, cy-r*0.20, r*0.08, r*0.045, furCream)
		cv.fillCircle(cx-r*0.38, cy+r*0.12, r*0.11, blush)
		cv.fillCircle(cx+r*0.38, cy+r*0.12, r*0.11, blush)
		for _, dir := range []float64{-1, 1} {
			ex, ey := cx+dir*r*0.24, cy-r*0.04
			cv.fillCircle(ex, ey, r*0.085, darkInk)
			cv.fillCircle(ex-r*0.025, ey-r*0.025, r*0.03, color.NRGBA{0xFF, 0xFF, 0xFF, 0xFF})
		}
		cv.fillEllipse(cx, cy+r*0.10, r*0.08, r*0.055, darkInk)
		cv.strokeSmileArc(cx-r*0.09, cy+r*0.17, r*0.09, r*0.025, darkInk)
		cv.strokeSmileArc(cx+r*0.09, cy+r*0.17, r*0.09, r*0.025, darkInk)

	case 2:
		// 2: 暖杏奶油底 · 歪头小橘猫
		cv.fillCircle(cx, cy, r*1.5, color.NRGBA{0xFF, 0xF3, 0xD9, 0xFF})
		catOrange := color.NRGBA{0xF5, 0xA6, 0x42, 0xFF}
		stripeDark := color.NRGBA{0xD9, 0x79, 0x25, 0xFF}
		catCream := color.NRGBA{0xFF, 0xFA, 0xF0, 0xFF}
		nosePink := color.NRGBA{0xF2, 0x7D, 0x7D, 0xFF}
		darkInk := color.NRGBA{0x3A, 0x2A, 0x22, 0xFF}

		for _, dir := range []float64{-1, 1} {
			cv.fillTriangle(cx+dir*r*0.20, cy-r*0.26, cx+dir*r*0.58, cy-r*0.70, cx+dir*r*0.64, cy-r*0.08, catOrange)
			cv.fillTriangle(cx+dir*r*0.28, cy-r*0.26, cx+dir*r*0.52, cy-r*0.55, cx+dir*r*0.55, cy-r*0.16, color.NRGBA{0xF6, 0xA5, 0xA5, 0xFF})
		}
		cv.fillCircle(cx, cy+r*0.86, r*0.58, catOrange)
		cv.fillRoundRect(cx, cy+r*0.09, r*0.60, r*0.51, r*0.48, catOrange)
		for i := -1; i <= 1; i++ {
			sx := cx + float64(i)*r*0.13
			cv.strokeSegment(sx, cy-r*0.39, sx, cy-r*0.22, r*0.032, stripeDark)
		}
		cv.fillEllipse(cx, cy+r*0.22, r*0.28, r*0.18, catCream)
		cv.fillCircle(cx-r*0.38, cy+r*0.12, r*0.10, color.NRGBA{0xF2, 0x7D, 0x7D, 0xB0})
		cv.fillCircle(cx+r*0.38, cy+r*0.12, r*0.10, color.NRGBA{0xF2, 0x7D, 0x7D, 0xB0})
		for _, dir := range []float64{-1, 1} {
			ex, ey := cx+dir*r*0.24, cy-r*0.04
			cv.fillCircle(ex, ey, r*0.09, darkInk)
			cv.fillCircle(ex-r*0.025, ey-r*0.025, r*0.032, color.NRGBA{0xFF, 0xFF, 0xFF, 0xFF})
		}
		cv.fillCircle(cx, cy+r*0.10, r*0.065, nosePink)
		cv.strokeSmileArc(cx-r*0.08, cy+r*0.17, r*0.08, r*0.022, darkInk)
		cv.strokeSmileArc(cx+r*0.08, cy+r*0.17, r*0.08, r*0.022, darkInk)

	case 3:
		// 3: 嫩竹浅绿底 · 头顶农屿小嫩芽的呆萌小熊猫（userID=570 -> 570%4+1 == 3 命中款）
		cv.fillCircle(cx, cy, r*1.5, color.NRGBA{0xD6, 0xF2, 0xE0, 0xFF})
		cv.fillCircle(cx-r*0.42, cy-r*0.42, r*0.28, color.NRGBA{0xEA, 0xFB, 0xF0, 0xE0})
		charcoal := color.NRGBA{0x2F, 0x36, 0x32, 0xFF}
		creamWhite := color.NRGBA{0xFF, 0xFD, 0xF9, 0xFF}
		blushPink := color.NRGBA{0xF6, 0x96, 0x8F, 0xD8}

		cv.fillCircle(cx-r*0.44, cy-r*0.42, r*0.24, charcoal)
		cv.fillCircle(cx+r*0.44, cy-r*0.42, r*0.24, charcoal)
		cv.fillCircle(cx, cy+r*0.86, r*0.62, charcoal)
		cv.fillRoundRect(cx, cy+r*0.08, r*0.60, r*0.52, r*0.50, creamWhite)

		// 头顶农屿小嫩芽
		cv.strokeSegment(cx, cy-r*0.43, cx, cy-r*0.60, r*0.026, color.NRGBA{0x2E, 0x8B, 0x57, 0xFF})
		cv.fillEllipse(cx-r*0.10, cy-r*0.62, r*0.10, r*0.058, color.NRGBA{0x6C, 0xC2, 0x4A, 0xFF})
		cv.fillEllipse(cx+r*0.10, cy-r*0.60, r*0.095, r*0.055, color.NRGBA{0x47, 0xA4, 0x67, 0xFF})

		for _, dir := range []float64{-1, 1} {
			cv.fillEllipse(cx+dir*r*0.25, cy-r*0.015, r*0.16, r*0.125, charcoal)
			ex, ey := cx+dir*r*0.23, cy-r*0.03
			cv.fillCircle(ex-r*0.02, ey-r*0.03, r*0.048, color.NRGBA{0xFF, 0xFF, 0xFF, 0xFF})
			cv.fillCircle(ex+r*0.03, ey+r*0.03, r*0.022, color.NRGBA{0xFF, 0xFF, 0xFF, 0xC8})
		}
		cv.fillCircle(cx-r*0.38, cy+r*0.16, r*0.11, blushPink)
		cv.fillCircle(cx+r*0.38, cy+r*0.16, r*0.11, blushPink)
		cv.fillEllipse(cx, cy+r*0.12, r*0.08, r*0.05, charcoal)
		cv.strokeSmileArc(cx-r*0.08, cy+r*0.18, r*0.08, r*0.024, charcoal)
		cv.strokeSmileArc(cx+r*0.08, cy+r*0.18, r*0.08, r*0.024, charcoal)

	default:
		// 4: 晨光浅黄底 · 软萌小白兔
		cv.fillCircle(cx, cy, r*1.5, color.NRGBA{0xFF, 0xF5, 0xCC, 0xFF})
		bunnyWhite := color.NRGBA{0xFF, 0xFF, 0xFF, 0xFF}
		earPink := color.NRGBA{0xF9, 0xB4, 0xB8, 0xFF}
		darkInk := color.NRGBA{0x42, 0x31, 0x2B, 0xFF}

		for _, dir := range []float64{-1, 1} {
			cv.fillRoundRect(cx+dir*r*0.24, cy-r*0.50, r*0.14, r*0.28, r*0.14, bunnyWhite)
			cv.fillRoundRect(cx+dir*r*0.24, cy-r*0.48, r*0.08, r*0.20, r*0.08, earPink)
		}
		cv.fillCircle(cx, cy+r*0.86, r*0.55, bunnyWhite)
		cv.fillRoundRect(cx, cy+r*0.13, r*0.56, r*0.47, r*0.46, bunnyWhite)
		cv.fillCircle(cx-r*0.34, cy+r*0.16, r*0.11, earPink)
		cv.fillCircle(cx+r*0.34, cy+r*0.16, r*0.11, earPink)
		for _, dir := range []float64{-1, 1} {
			ex, ey := cx+dir*r*0.22, cy+r*0.02
			cv.fillCircle(ex, ey, r*0.075, darkInk)
			cv.fillCircle(ex-r*0.02, ey-r*0.02, r*0.026, bunnyWhite)
		}
		cv.fillCircle(cx, cy+r*0.13, r*0.055, color.NRGBA{0xF2, 0x7D, 0x8E, 0xFF})
	}

	var buf bytes.Buffer
	_ = png.Encode(&buf, cv.img)
	return buf.Bytes()
}
