package process

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Group owns a non-inheritable kill-on-close Job Object. Its handle, not the
// process ID, identifies the lifetime boundary even after cmd.Wait returns.
type Group struct {
	mu  sync.Mutex
	job windows.Handle
}

func forwardLock(cmd *exec.Cmd, lock *os.File) (uintptr, func(), error) {
	if attr := cmd.SysProcAttr; attr != nil && (attr.NoInheritHandles || attr.ParentProcess != 0) {
		return 0, nil, errors.New("execution lock requires direct handle inheritance")
	}
	parent := windows.CurrentProcess()
	var dup windows.Handle
	err := windows.DuplicateHandle(parent, windows.Handle(lock.Fd()), parent, &dup, 0, true, windows.DUPLICATE_SAME_ACCESS)
	runtime.KeepAlive(lock)
	if err != nil {
		return 0, nil, fmt.Errorf("duplicate execution lock: %w", err)
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	attr := cmd.SysProcAttr
	attr.AdditionalInheritedHandles = append(attr.AdditionalInheritedHandles, syscall.Handle(dup))
	return uintptr(dup), func() { windows.CloseHandle(dup) }, nil
}

func start(cmd *exec.Cmd, _ bool, launch func() error) (*Group, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create process job: %w", err)
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		windows.CloseHandle(job)
		return nil, fmt.Errorf("configure process job: %w", err)
	}

	// An ordinary Start followed by AssignProcessToJobObject gives the child
	// time to spawn unconstrained descendants. Do not run user code until the
	// process is in the job. Never fall back to an unmanaged launch.
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	if err := launch(); err != nil {
		windows.CloseHandle(job)
		return nil, err
	}
	if err := assignAndResume(job, uint32(cmd.Process.Pid)); err != nil {
		_ = cmd.Process.Kill()
		windows.CloseHandle(job)
		_ = cmd.Wait()
		return nil, fmt.Errorf("start contained process: %w", err)
	}
	return &Group{job: job}, nil
}

var processIDOfThread = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessIdOfThread")

func assignAndResume(job windows.Handle, pid uint32) error {
	// cmd still owns the original process handle, which pins the PID.
	child, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(child)
	if err := windows.AssignProcessToJobObject(job, child); err != nil {
		return fmt.Errorf("assign process job: %w", err)
	}

	// os/exec closes the initial thread handle. Find the suspended primary
	// thread and re-check ownership on that handle before resuming it.
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	var t windows.ThreadEntry32
	t.Size = uint32(unsafe.Sizeof(t))
	for err = windows.Thread32First(snapshot, &t); err == nil; err = windows.Thread32Next(snapshot, &t) {
		if t.OwnerProcessID != pid {
			continue
		}
		thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME|windows.THREAD_QUERY_LIMITED_INFORMATION, false, t.ThreadID)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(thread)
		owner, _, _ := processIDOfThread.Call(uintptr(thread))
		if uint32(owner) != pid {
			return errors.New("initial thread owner changed")
		}
		count, err := windows.ResumeThread(thread)
		if err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf("unexpected initial thread suspend count %d", count)
		}
		return nil
	}
	return fmt.Errorf("locate initial thread: %w", err)
}

// Layout of JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type accounting struct {
	userTime, kernelTime, periodUser, periodKernel int64
	faults, total, active, terminated              uint32
}

func (g *Group) drained() (bool, error) {
	if g.job == 0 {
		return false, os.ErrClosed
	}
	var a accounting
	err := windows.QueryInformationJobObject(g.job, windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&a)), uint32(unsafe.Sizeof(a)), nil)
	return a.active == 0, err
}

// Drained reports whether all descendants have exited.
func (g *Group) Drained() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	empty, err := g.drained()
	return err == nil && empty
}

// Interrupt cancels the job. Console signals require a shared console and may
// reach unrelated processes, so use the dedicated job for GUI hosts as well.
func (g *Group) Interrupt() error { return g.Kill() }

// Kill terminates the job, including descendants that outlived their leader.
func (g *Group) Kill() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.job == 0 {
		return os.ErrClosed
	}
	if empty, err := g.drained(); err == nil && empty {
		return nil
	}
	if err := windows.TerminateJobObject(g.job, 1); err != nil {
		return err
	}
	// TerminateJobObject is asynchronous. Do not report cleanup or return
	// worktree ownership while descendants can still hold the execution lock.
	deadline := time.Now().Add(5 * time.Second)
	for {
		empty, err := g.drained()
		if err != nil || empty {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("process job did not drain after termination")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Close releases the job handle and kills any remaining members. A later
// operation must never act on a handle value recycled by Windows.
func (g *Group) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.job == 0 {
		return os.ErrClosed
	}
	err := windows.CloseHandle(g.job)
	g.job = 0
	return err
}
