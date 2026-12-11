package edge

// ICoreWebView2EnvironmentOptions 的最小实现。
//
// 为什么必须自己实现：WebView2 支持用环境变量 WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS
// 追加浏览器参数，但本机运行时 155.0.4283.62 的全部二进制里都找不到这个字符串
// （同期的 WEBVIEW2_USER_DATA_FOLDER 等三个变量都是明文存在于加载器中），
// 说明该版本不认这个变量。唯一稳定通路是给 CreateCoreWebView2EnvironmentWithOptions
// 传一个非空的 ICoreWebView2EnvironmentOptions。

import (
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	sOK           = 0x00000000
	eNoInterface  = 0x80004002
	eInvalidArg   = 0x80070057
)

var (
	iidIUnknown = windows.GUID{
		Data1: 0x00000000, Data2: 0x0000, Data3: 0x0000,
		Data4: [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46},
	}
	iidEnvironmentOptions = windows.GUID{
		Data1: 0x2FDE08A8, Data2: 0x1E9A, Data3: 0x4766,
		Data4: [8]byte{0x8C, 0x05, 0x95, 0xA9, 0xCE, 0xB9, 0xD1, 0xC5},
	}

	ole32DLL          = windows.NewLazySystemDLL("ole32.dll")
	procCoTaskMemAlloc = ole32DLL.NewProc("CoTaskMemAlloc")
)

// coTaskMemUTF16 把 Go 字符串复制到 COM 任务分配器管理的内存里。
// 调用方（WebView2）会用 CoTaskMemFree 释放，所以不能返回 Go 内存。
func coTaskMemUTF16(s string) uintptr {
	u := windows.StringToUTF16(s)
	p, _, _ := procCoTaskMemAlloc.Call(uintptr(len(u) * 2))
	if p == 0 {
		return 0
	}
	dst := (*[1 << 20]uint16)(unsafe.Pointer(p))[:len(u):len(u)]
	copy(dst, u)
	return p
}

type _ICoreWebView2EnvironmentOptionsVtbl struct {
	_IUnknownVtbl
	GetAdditionalBrowserArguments             ComProc
	PutAdditionalBrowserArguments             ComProc
	GetLanguage                               ComProc
	PutLanguage                               ComProc
	GetTargetCompatibleBrowserVersion         ComProc
	PutTargetCompatibleBrowserVersion         ComProc
	GetAllowSingleSignOnUsingOSPrimaryAccount ComProc
	PutAllowSingleSignOnUsingOSPrimaryAccount ComProc
}

type ICoreWebView2EnvironmentOptions struct {
	vtbl *_ICoreWebView2EnvironmentOptionsVtbl
	refs int32
	args string
}

func _ICoreWebView2EnvironmentOptionsQueryInterface(this *ICoreWebView2EnvironmentOptions, refiid, object uintptr) uintptr {
	if refiid == 0 || object == 0 {
		return eInvalidArg
	}
	iid := (*windows.GUID)(unsafe.Pointer(refiid))
	// 只认 IUnknown 和本接口，其余一律 E_NOINTERFACE；
	// 若对所有 IID 都应答 S_OK，浏览器拿到的 vtable 会与它期待的接口错位。
	if *iid != iidIUnknown && *iid != iidEnvironmentOptions {
		*(*uintptr)(unsafe.Pointer(object)) = 0
		return eNoInterface
	}
	*(*uintptr)(unsafe.Pointer(object)) = uintptr(unsafe.Pointer(this))
	atomic.AddInt32(&this.refs, 1)
	return sOK
}

func _ICoreWebView2EnvironmentOptionsAddRef(this *ICoreWebView2EnvironmentOptions) uintptr {
	return uintptr(atomic.AddInt32(&this.refs, 1))
}

func _ICoreWebView2EnvironmentOptionsRelease(this *ICoreWebView2EnvironmentOptions) uintptr {
	left := atomic.AddInt32(&this.refs, -1)
	if left <= 0 {
		return 0
	}
	return uintptr(left)
}

func _ICoreWebView2EnvironmentOptionsGetAdditionalBrowserArguments(this *ICoreWebView2EnvironmentOptions, value uintptr) uintptr {
	if value == 0 {
		return eInvalidArg
	}
	*(*uintptr)(unsafe.Pointer(value)) = coTaskMemUTF16(this.args)
	return sOK
}

func _ICoreWebView2EnvironmentOptionsPutAdditionalBrowserArguments(this *ICoreWebView2EnvironmentOptions, value uintptr) uintptr {
	if value == 0 {
		this.args = ""
		return sOK
	}
	this.args = windows.UTF16PtrToString((*uint16)(unsafe.Pointer(value)))
	return sOK
}

func _ICoreWebView2EnvironmentOptionsGetLanguage(this *ICoreWebView2EnvironmentOptions, value uintptr) uintptr {
	if value == 0 {
		return eInvalidArg
	}
	*(*uintptr)(unsafe.Pointer(value)) = coTaskMemUTF16("zh-CN")
	return sOK
}

func _ICoreWebView2EnvironmentOptionsPutLanguage(this *ICoreWebView2EnvironmentOptions, value uintptr) uintptr {
	return sOK
}

func _ICoreWebView2EnvironmentOptionsGetTargetCompatibleBrowserVersion(this *ICoreWebView2EnvironmentOptions, value uintptr) uintptr {
	if value == 0 {
		return eInvalidArg
	}
	// 空串会让运行时无法判断兼容版本，进而把整个 options 判为非法（E_INVALIDARG）。
	*(*uintptr)(unsafe.Pointer(value)) = coTaskMemUTF16("120.0.0.0")
	return sOK
}

func _ICoreWebView2EnvironmentOptionsPutTargetCompatibleBrowserVersion(this *ICoreWebView2EnvironmentOptions, value uintptr) uintptr {
	return sOK
}

func _ICoreWebView2EnvironmentOptionsGetAllowSingleSignOn(this *ICoreWebView2EnvironmentOptions, value uintptr) uintptr {
	if value == 0 {
		return eInvalidArg
	}
	*(*int32)(unsafe.Pointer(value)) = 0
	return sOK
}

func _ICoreWebView2EnvironmentOptionsPutAllowSingleSignOn(this *ICoreWebView2EnvironmentOptions, value uintptr) uintptr {
	return sOK
}

var _ICoreWebView2EnvironmentOptionsFn = _ICoreWebView2EnvironmentOptionsVtbl{	_IUnknownVtbl{
		NewComProc(_ICoreWebView2EnvironmentOptionsQueryInterface),
		NewComProc(_ICoreWebView2EnvironmentOptionsAddRef),
		NewComProc(_ICoreWebView2EnvironmentOptionsRelease),
	},
	NewComProc(_ICoreWebView2EnvironmentOptionsGetAdditionalBrowserArguments),
	NewComProc(_ICoreWebView2EnvironmentOptionsPutAdditionalBrowserArguments),
	NewComProc(_ICoreWebView2EnvironmentOptionsGetLanguage),
	NewComProc(_ICoreWebView2EnvironmentOptionsPutLanguage),
	NewComProc(_ICoreWebView2EnvironmentOptionsGetTargetCompatibleBrowserVersion),
	NewComProc(_ICoreWebView2EnvironmentOptionsPutTargetCompatibleBrowserVersion),
	NewComProc(_ICoreWebView2EnvironmentOptionsGetAllowSingleSignOn),
	NewComProc(_ICoreWebView2EnvironmentOptionsPutAllowSingleSignOn),
}

// NewICoreWebView2EnvironmentOptions 创建一个带附加浏览器参数的环境选项对象。
// 返回值的地址即 COM 接口指针（首个字段就是 vtable 指针）。
func NewICoreWebView2EnvironmentOptions(additionalBrowserArguments string) *ICoreWebView2EnvironmentOptions {
	return &ICoreWebView2EnvironmentOptions{
		vtbl: &_ICoreWebView2EnvironmentOptionsFn,
		refs: 1,
		args: additionalBrowserArguments,
	}
}

func (o *ICoreWebView2EnvironmentOptions) AddRef() uintptr {
	return uintptr(atomic.AddInt32(&o.refs, 1))
}

func (o *ICoreWebView2EnvironmentOptions) Release() uintptr {
	return uintptr(atomic.AddInt32(&o.refs, -1))
}

func (o *ICoreWebView2EnvironmentOptions) AdditionalBrowserArguments() string {
	return o.args
}
