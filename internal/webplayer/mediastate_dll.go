//go:build windows

package webplayer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"audiostream/internal/logx"
)

// smtcDLLData 仅在启用 smtcembed 构建标签时填充。
var smtcDLLData []byte

// ---- DLL 加载（进程内一次）----
var (
	smtcOnce   sync.Once
	smtcLoaded bool
	smtcErr    error

	dllHandle *syscall.DLL
	procInit  *syscall.Proc
	procQuery *syscall.Proc
	procClose *syscall.Proc
)

func loadSmtcDLL() error {
	smtcOnce.Do(func() {
		if len(smtcDLLData) == 0 {
			smtcErr = errors.New("未嵌入 SMTC DLL，请使用构建脚本重新构建")
			return
		}
		// Write DLL to a unique temp path based on content hash
		// This avoids file locks from previous crashed processes
		hash := sha256.Sum256(smtcDLLData)
		name := hex.EncodeToString(hash[:8]) + ".dll"
		dllPath := filepath.Join(os.TempDir(), "audiostream", name)

		if err := os.MkdirAll(filepath.Dir(dllPath), 0755); err != nil {
			smtcErr = fmt.Errorf("create temp dir: %w", err)
			return
		}

		// Only write if not already there
		if _, err := os.Stat(dllPath); os.IsNotExist(err) {
			if err := os.WriteFile(dllPath, smtcDLLData, 0755); err != nil {
				smtcErr = fmt.Errorf("write dll: %w", err)
				return
			}
		}

		h, err := syscall.LoadDLL(dllPath)
		if err != nil {
			smtcErr = fmt.Errorf("load dll: %w", err)
			return
		}
		dllHandle = h

		procInit, err = h.FindProc("SmtcInit")
		if err != nil {
			smtcErr = fmt.Errorf("find SmtcInit: %w", err)
			return
		}
		procQuery, err = h.FindProc("SmtcQuery")
		if err != nil {
			smtcErr = fmt.Errorf("find SmtcQuery: %w", err)
			return
		}
		procClose, err = h.FindProc("SmtcClose")
		if err != nil {
			smtcErr = fmt.Errorf("find SmtcClose: %w", err)
			return
		}

		r1, _, _ := procInit.Call()
		if r1 != 0 {
			smtcErr = errors.New("SmtcInit failed")
			return
		}
		smtcLoaded = true
	})
	return smtcErr
}

// ---- 专用 worker：所有 DLL 调用固定在一个 OS 线程上 ----
//
// 崩溃根因：SmtcQuery 内部使用 C++/WinRT（SMTC），而调用它的 Go goroutine
// 从未初始化 COM/WinRT apartment（C++/WinRT 要求每个使用 WinRT 的线程先
// init_apartment）。Go goroutine 会在 OS 线程之间迁移，线程身份不稳定；
// 一旦出现真实 SMTC 会话对象（非 agile，需要跨 apartment 编组），在无
// apartment 的线程上直接调用就会访问冲突，导致整个进程 fatal error 崩溃
// （本次即 500ms 媒体状态轮询 goroutine 在 mediastate_dll.go:93 崩溃）。
//
// 修复：单一 worker goroutine 用 runtime.LockOSThread 固定到专属 OS 线程，
// 先在该线程上 CoInitializeEx(COINIT_MULTITHREADED)（与 C++/WinRT 的
// winrt::init_apartment(multi_threaded) 完全等价，均调用 CoInitializeEx，
// 见 SDK cppwinrt/winrt/base.h），使本线程加入进程级 MTA；之后 DLL 内
// MTA 创建的 SMTC 对象（manager/session/collection）全部可同线程直接调用，
// 不再需要跨 apartment 编组。所有 SmtcInit/SmtcQuery/SmtcClose 串行执行。

var (
	workerOnce  sync.Once
	workerReady chan struct{} // worker 完成加载后关闭（成功或失败）
	workerDone  chan struct{} // worker 退出后关闭
	queryCh     chan queryReq
	quitCh      chan struct{} // 关闭后 worker 执行清理并退出

	dllMu   sync.RWMutex
	dllOpen bool // worker 存活且 DLL 可用
)

type queryReq struct {
	buf  []byte
	done chan int32
}

func smtcWorker() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(workerDone)

	// 加入进程级 MTA（COINIT_MULTITHREADED == 0）。
	// 返回值 0 = S_OK，1 = S_FALSE（线程已在 MTA 中，视为成功）。
	if hr := initComApartment(); hr != 0 && hr != 1 {
		smtcErr = fmt.Errorf("CoInitializeEx failed: hr=0x%08x", uint32(hr))
		logx.Debugf("media", "[MediaState] SMTC worker 初始化 COM 失败: %v", smtcErr)
		close(workerReady)
		return
	}
	defer uninitComApartment()

	if err := loadSmtcDLL(); err != nil {
		logx.Debugf("media", "[MediaState] SMTC DLL 加载失败: %v", err)
		close(workerReady)
		return
	}

	dllMu.Lock()
	dllOpen = true
	dllMu.Unlock()
	close(workerReady)

	for {
		select {
		case req := <-queryCh:
			r1, _, _ := procQuery.Call(
				uintptr(unsafe.Pointer(&req.buf[0])),
				uintptr(len(req.buf)),
			)
			req.done <- int32(r1)
		case <-quitCh:
			if procClose != nil {
				procClose.Call()
			}
			if dllHandle != nil {
				dllHandle.Release()
				dllHandle = nil
			}
			dllMu.Lock()
			dllOpen = false
			dllMu.Unlock()
			return
		}
	}
}

func startSmtcWorker() {
	workerOnce.Do(func() {
		workerReady = make(chan struct{})
		workerDone = make(chan struct{})
		queryCh = make(chan queryReq, 32)
		quitCh = make(chan struct{})
		go smtcWorker()
	})
}

func querySmtcViaDLL() *smtcState {
	startSmtcWorker()

	select {
	case <-workerReady:
	case <-time.After(15 * time.Second):
		return nil
	}

	dllMu.RLock()
	open := dllOpen
	dllMu.RUnlock()
	if !open {
		return nil
	}

	req := queryReq{
		buf:  make([]byte, 4096),
		done: make(chan int32, 1),
	}
	select {
	case queryCh <- req:
	case <-quitCh:
		return nil
	case <-time.After(2 * time.Second):
		return nil
	}
	select {
	case n := <-req.done:
		if n <= 0 {
			return nil
		}
		var s smtcState
		if err := json.Unmarshal(req.buf[:n], &s); err != nil {
			return nil
		}
		if !s.HasSession {
			return nil
		}
		return &s
	case <-time.After(2 * time.Second):
		return nil
	}
}

// CloseSmtcDLL 释放 SMTC DLL 资源（清理在 worker 线程上执行）。
func CloseSmtcDLL() {
	dllMu.Lock()
	open := dllOpen
	dllOpen = false
	dllMu.Unlock()
	if !open {
		return
	}

	select {
	case <-quitCh:
		return // 已在关闭
	default:
	}
	close(quitCh)

	// 等待 worker 完成 SmtcClose + Release + CoUninitialize（有限超时，
	// 避免 WinRT 卡死拖住关机）。
	select {
	case <-workerDone:
	case <-time.After(3 * time.Second):
	}
}

// ---- 线程 COM 初始化（等价于 winrt::init_apartment(multi_threaded)）----

var (
	modOle32     = syscall.NewLazyDLL("ole32.dll")
	procCoInitEx = modOle32.NewProc("CoInitializeEx")
	procCoUninit = modOle32.NewProc("CoUninitialize")
)

// initComApartment 让当前线程加入进程级 MTA，返回 HRESULT。
func initComApartment() uintptr {
	hr, _, _ := procCoInitEx.Call(0, 0) // COINIT_MULTITHREADED
	return hr
}

func uninitComApartment() {
	procCoUninit.Call()
}
