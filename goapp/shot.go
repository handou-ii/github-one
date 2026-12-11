package main

import (
	"fmt"
	"image"
	"image/png"
	"os"
	"syscall"
	"unsafe"
)

// 自截窗口：BitBlt 屏幕到自建的 DIB 段，直接从内存取像素。
// 不用 GetDIBits（受"位图不得被选入 DC"等约束，实测返回 0），
// 也不用 PrintWindow（WebView2 合成层未必响应 WM_PRINT）。

var (
	user32 = syscall.NewLazyDLL("user32.dll")
	gdi32  = syscall.NewLazyDLL("gdi32.dll")

	procGetWindowRect    = user32.NewProc("GetWindowRect")
	procGetSystemMetrics = user32.NewProc("GetSystemMetrics")
	procGetDC            = user32.NewProc("GetDC")
	procReleaseDC        = user32.NewProc("ReleaseDC")
	procSetForegroundWin = user32.NewProc("SetForegroundWindow")
	procPrintWindow     = user32.NewProc("PrintWindow")
	procShowWindow       = user32.NewProc("ShowWindow")

	procCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	procCreateDIBSection   = gdi32.NewProc("CreateDIBSection")
	procSelectObject       = gdi32.NewProc("SelectObject")
	procBitBlt             = gdi32.NewProc("BitBlt")
	procGdiFlush           = gdi32.NewProc("GdiFlush")
	procDeleteObject       = gdi32.NewProc("DeleteObject")
	procDeleteDC           = gdi32.NewProc("DeleteDC")
)

type winRect struct {
	Left, Top, Right, Bottom int32
}

type bitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

type bitmapInfo struct {
	Header bitmapInfoHeader
	Colors [3]uint32
}

const (
	srcCopy   = 0x00CC0020
	swRestore = 9
	biRGB     = 0
	dibRGBCol = 0
)

func captureWindow(hwnd uintptr, path string) error {
	if hwnd != 0 {
		procShowWindow.Call(hwnd, uintptr(swRestore))
		procSetForegroundWin.Call(hwnd)
	}

	var r winRect
	if hwnd != 0 {
		procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
	}
	if r.Right <= r.Left || r.Bottom <= r.Top {
		sw, _, _ := procGetSystemMetrics.Call(0)
		sh, _, _ := procGetSystemMetrics.Call(1)
		if sw == 0 || sh == 0 {
			return fmt.Errorf("取屏失败：窗口矩形为空且 GetSystemMetrics 返回 0")
		}
		r = winRect{0, 0, int32(sw), int32(sh)}
	}

	w := int(r.Right - r.Left)
	h := int(r.Bottom - r.Top)

	screenDC, _, e1 := procGetDC.Call(0)
	if screenDC == 0 {
		return fmt.Errorf("GetDC 失败: %v", e1)
	}
	defer procReleaseDC.Call(0, screenDC)

	memDC, _, e2 := procCreateCompatibleDC.Call(screenDC)
	if memDC == 0 {
		return fmt.Errorf("CreateCompatibleDC 失败: %v", e2)
	}
	defer procDeleteDC.Call(memDC)

	info := bitmapInfo{}
	info.Header.Size = uint32(unsafe.Sizeof(info.Header))
	info.Header.Width = int32(w)
	info.Header.Height = -int32(h) // 负高度 = 自上而下存储
	info.Header.Planes = 1
	info.Header.BitCount = 32
	info.Header.Compression = biRGB

	var bits unsafe.Pointer
	bmp, _, e3 := procCreateDIBSection.Call(
		screenDC,
		uintptr(unsafe.Pointer(&info)),
		uintptr(dibRGBCol),
		uintptr(unsafe.Pointer(&bits)),
		0, 0,
	)
	if bmp == 0 || bits == nil {
		return fmt.Errorf("CreateDIBSection(%dx%d) 失败: %v", w, h, e3)
	}
	defer procDeleteObject.Call(bmp)

	old, _, _ := procSelectObject.Call(memDC, bmp)
	// 优先 PrintWindow(PW_RENDERFULLCONTENT)：让窗口把自己画进我们的 DC，
	// 不受遮挡影响。之前只用 BitBlt 从屏幕取像素，只要别的窗口盖在上面，
	// 截到的就是别人的画面（实测截到过一个叠在上层的浏览器窗口）。
	var ret uintptr
	var e4 error
	printed, _, _ := procPrintWindow.Call(hwnd, memDC, 2)
	if printed != 0 {
		ret = 1
	} else {
		ret, _, e4 = procBitBlt.Call(
			memDC, 0, 0, uintptr(w), uintptr(h),
			screenDC, uintptr(r.Left), uintptr(r.Top), srcCopy,
		)
		if ret == 0 {
			procSelectObject.Call(memDC, old)
			return fmt.Errorf("PrintWindow 与 BitBlt(%dx%d @ %d,%d) 均失败: %v", w, h, r.Left, r.Top, e4)
		}
	}
	procSelectObject.Call(memDC, old)
	procGdiFlush.Call()

	data := unsafe.Slice((*byte)(bits), w*h*4)

	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := (y*w + x) * 4
			o := y*img.Stride + x*4
			img.Pix[o+0] = data[i+2] // DIB 是 BGRA，转 RGBA
			img.Pix[o+1] = data[i+1]
			img.Pix[o+2] = data[i+0]
			img.Pix[o+3] = 0xFF
		}
	}

	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return png.Encode(f, img)
}
