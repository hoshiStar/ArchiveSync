package tray

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
)

// 四态图标用纯 Go 生成（不读盘、不嵌资源文件），任何平台编译路径都可用：
// 状态机单测与 stub 构建不依赖 GUI。真机上的观感在 Windows/macOS 实机验收时
// 再替换为设计资源，接口（IconPNG/IconICO）保持不变。

// iconSize 是图标边长（像素）。Windows ICO 与 macOS 菜单栏 PNG 共用。
const iconSize = 32

// stateColor 是四态的主色：正常绿 / 同步中蓝 / 已暂停黄 / 有问题红。
// 中心圆盘用状态色，深色圆环垫底保证在任何底色的任务栏上都可辨。
var stateColor = map[State]color.RGBA{
	StateIdle:    {R: 0x34, G: 0xC7, B: 0x59, A: 0xFF},
	StateSyncing: {R: 0x0A, G: 0x84, B: 0xFF, A: 0xFF},
	StatePaused:  {R: 0xFF, G: 0xD6, B: 0x0A, A: 0xFF},
	StateError:   {R: 0xFF, G: 0x45, B: 0x3A, A: 0xFF},
}

// IconPNG 生成某状态的菜单栏 PNG（macOS 用）。
func IconPNG(s State) []byte {
	img := image.NewRGBA(image.Rect(0, 0, iconSize, iconSize))
	ring := color.RGBA{R: 0x2A, G: 0x2A, B: 0x2A, A: 0xFF}
	main, ok := stateColor[s]
	if !ok {
		main = stateColor[StateError]
	}
	cx, cy := float64(iconSize)/2-0.5, float64(iconSize)/2-0.5
	outerR, innerR := 13.0, 9.0
	for y := 0; y < iconSize; y++ {
		for x := 0; x < iconSize; x++ {
			d2 := (float64(x)-cx)*(float64(x)-cx) + (float64(y)-cy)*(float64(y)-cy)
			switch {
			case d2 <= innerR*innerR:
				img.Set(x, y, main)
			case d2 <= outerR*outerR:
				img.Set(x, y, ring)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		// 内存图像编码不会失败；万一失败返回空，调用方回退上一张图标。
		return nil
	}
	return buf.Bytes()
}

// IconICO 把 IconPNG 包进单张 32x32 的 ICO 容器（Windows 通知区用，
// systray 在 Windows 上要求 .ico 或内嵌 PNG 的 ICO）。
func IconICO(s State) []byte {
	pngData := IconPNG(s)
	if len(pngData) == 0 {
		return nil
	}
	// ICONDIR(6) + ICONDIRENTRY(16) + PNG。
	ico := make([]byte, 22+len(pngData))
	ico[2], ico[3] = 1, 0 // type = 1（图标），小端
	ico[4], ico[5] = 1, 0 // count = 1
	ico[6] = byte(iconSize)
	ico[7] = byte(iconSize)
	// wPlanes(10-11) / wBitCount(12-13) 保持 0。
	ico[14] = byte(len(pngData))
	ico[15] = byte(len(pngData) >> 8)
	ico[16] = byte(len(pngData) >> 16)
	ico[17] = byte(len(pngData) >> 24)
	ico[18] = 22 // dwImageOffset
	copy(ico[22:], pngData)
	return ico
}
