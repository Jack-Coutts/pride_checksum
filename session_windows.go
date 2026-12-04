//go:build windows

package main

import (
	"runtime"
	"syscall"
)

const (
	enableQuickEditMode = 0x0040
	enableExtendedFlags = 0x0080
	esSystemRequired    = 0x00000001
	esContinuous        = 0x80000000
)

var (
	kernel32                    = syscall.NewLazyDLL("kernel32.dll")
	procSetConsoleMode          = kernel32.NewProc("SetConsoleMode")
	procSetThreadExecutionState = kernel32.NewProc("SetThreadExecutionState")
)

func prepareSession() func() {
	restoreConsole := disableQuickEdit()
	restorePower := keepAwake()
	return func() {
		restorePower()
		restoreConsole()
	}
}

func disableQuickEdit() func() {
	var outMode uint32
	if err := syscall.GetConsoleMode(syscall.Stdout, &outMode); err != nil {
		return func() {}
	}
	var inMode uint32
	if err := syscall.GetConsoleMode(syscall.Stdin, &inMode); err != nil {
		return func() {}
	}
	if inMode&enableQuickEditMode == 0 {
		return func() {}
	}
	if err := procSetConsoleMode.Find(); err != nil {
		return func() {}
	}

	// ENABLE_EXTENDED_FLAGS must be set or Windows ignores changes to QuickEdit mode.
	newMode := (inMode &^ enableQuickEditMode) | enableExtendedFlags
	if err := setConsoleMode(syscall.Stdin, newMode); err != nil {
		return func() {}
	}
	return func() {
		_ = setConsoleMode(syscall.Stdin, inMode|enableExtendedFlags)
	}
}

func setConsoleMode(handle syscall.Handle, mode uint32) error {
	r1, _, err := procSetConsoleMode.Call(uintptr(handle), uintptr(mode))
	if r1 == 0 {
		return err
	}
	return nil
}

func keepAwake() func() {
	if err := procSetThreadExecutionState.Find(); err != nil {
		return func() {}
	}

	ready := make(chan bool, 1)
	stop := make(chan struct{})
	done := make(chan struct{})

	go func() {
		// SetThreadExecutionState is per OS thread, so hold one thread until exit.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)

		r1, _, _ := procSetThreadExecutionState.Call(uintptr(esContinuous | esSystemRequired))
		if r1 == 0 {
			ready <- false
			return
		}
		ready <- true
		<-stop
		_, _, _ = procSetThreadExecutionState.Call(uintptr(esContinuous))
	}()

	if !<-ready {
		return func() {}
	}
	return func() {
		close(stop)
		<-done
	}
}
