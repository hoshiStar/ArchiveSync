package tray

import (
	"bytes"
	"image"
	"image/png"
	"testing"
)

func TestIconPNG(t *testing.T) {
	centers := map[State]colorRGB{}
	for _, s := range []State{StateIdle, StateSyncing, StatePaused, StateError} {
		raw := IconPNG(s)
		img, err := png.Decode(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("state %s: 解码 PNG 失败: %v", s, err)
		}
		bounds := img.Bounds()
		if bounds.Dx() != iconSize || bounds.Dy() != iconSize {
			t.Fatalf("state %s: 尺寸 = %dx%d, want %dx%d", s, bounds.Dx(), bounds.Dy(), iconSize, iconSize)
		}
		centers[s] = colorAt(img, iconSize/2, iconSize/2)
	}
	// 四态颜色必须两两不同（图标要在 3 秒内可辨）。
	states := []State{StateIdle, StateSyncing, StatePaused, StateError}
	for i := 0; i < len(states); i++ {
		for j := i + 1; j < len(states); j++ {
			if centers[states[i]] == centers[states[j]] {
				t.Errorf("%s 与 %s 中心颜色相同: %v", states[i], states[j], centers[states[i]])
			}
		}
	}
}

func TestIconICO(t *testing.T) {
	raw := IconICO(StateError)
	if len(raw) < 22+8 {
		t.Fatalf("ICO 太短: %d 字节", len(raw))
	}
	// ICONDIR：reserved=0、type=1、count=1（小端）。
	if raw[0] != 0 || raw[1] != 0 {
		t.Fatalf("reserved = %v", raw[0:2])
	}
	if raw[2] != 1 || raw[3] != 0 {
		t.Fatalf("type = %v, want 1 (LE)", raw[2:4])
	}
	if raw[4] != 1 || raw[5] != 0 {
		t.Fatalf("count = %v, want 1 (LE)", raw[4:6])
	}
	// ICONDIRENTRY：宽高（32 → 32）、planes/bpp、PNG 数据长度、偏移 22。
	if raw[6] != byte(iconSize) || raw[7] != byte(iconSize) {
		t.Fatalf("entry 尺寸 = %d/%d, want %d/%d", raw[6], raw[7], iconSize, iconSize)
	}
	size := uint32(raw[14]) | uint32(raw[15])<<8 | uint32(raw[16])<<16 | uint32(raw[17])<<24
	offset := uint32(raw[18]) | uint32(raw[19])<<8 | uint32(raw[20])<<16 | uint32(raw[21])<<24
	if offset != 22 {
		t.Fatalf("offset = %d, want 22", offset)
	}
	if int(size) != len(raw)-22 {
		t.Fatalf("PNG 数据长度 = %d, 实际剩余 = %d", size, len(raw)-22)
	}
	if !bytes.HasPrefix(raw[22:], []byte{0x89, 'P', 'N', 'G'}) {
		t.Fatal("ICO 内嵌数据应为 PNG")
	}
}

func TestIconBytesByPlatform(t *testing.T) {
	// 与平台约定一致：Windows 用 ICO，macOS 用 PNG（在 GUI 代码里通过
	// runtime.GOOS 选择；这里直接验证两个生成器都可用）。
	for _, s := range []State{StateIdle, StateSyncing, StatePaused, StateError} {
		if len(IconPNG(s)) == 0 {
			t.Fatalf("%s: 空 PNG", s)
		}
		if len(IconICO(s)) == 0 {
			t.Fatalf("%s: 空 ICO", s)
		}
	}
}

func TestIconPNGBadged_OrangeDotOverlay(t *testing.T) {
	// P0-4.2：接力待处置时托盘图标叠橙色点。
	base, err := png.Decode(bytes.NewReader(IconPNG(StateIdle)))
	if err != nil {
		t.Fatalf("基础图标解码失败: %v", err)
	}
	raw := IconPNGBadged(StateIdle)
	if len(raw) == 0 {
		t.Fatal("橙点图标为空")
	}
	if bytes.Equal(raw, IconPNG(StateIdle)) {
		t.Fatal("橙点图标应与基础图标不同")
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("橙点图标解码失败: %v", err)
	}
	if img.Bounds().Dx() != iconSize || img.Bounds().Dy() != iconSize {
		t.Fatalf("尺寸 = %dx%d, want %dx%d", img.Bounds().Dx(), img.Bounds().Dy(), iconSize, iconSize)
	}
	// 橙点中心是橙色，主盘中心仍是状态色（橙色只叠加，不替换主体）。
	if got := colorAt(img, badgeCenterX, badgeCenterY); got != (colorRGB{uint32(badgeOrange.R), uint32(badgeOrange.G), uint32(badgeOrange.B)}) {
		t.Errorf("橙点中心颜色 = %v, want %v", got, badgeOrange)
	}
	if got := colorAt(img, iconSize/2, iconSize/2); got != colorAt(base, iconSize/2, iconSize/2) {
		t.Errorf("主盘中心颜色被改变: %v != %v", colorAt(img, iconSize/2, iconSize/2), colorAt(base, iconSize/2, iconSize/2))
	}
}

func TestIconICOBadged(t *testing.T) {
	raw := IconICOBadged(StateError)
	if len(raw) < 22+8 {
		t.Fatalf("ICO 太短: %d 字节", len(raw))
	}
	if raw[2] != 1 || raw[3] != 0 || raw[4] != 1 || raw[5] != 0 {
		t.Fatalf("ICO 头不符: type/count = %v/%v", raw[2:4], raw[4:6])
	}
	if !bytes.HasPrefix(raw[22:], []byte{0x89, 'P', 'N', 'G'}) {
		t.Fatal("ICO 内嵌数据应为 PNG")
	}
}

type colorRGB struct{ r, g, b uint32 }

func colorAt(img image.Image, x, y int) colorRGB {
	r, g, b, _ := img.At(x, y).RGBA()
	return colorRGB{r >> 8, g >> 8, b >> 8}
}
