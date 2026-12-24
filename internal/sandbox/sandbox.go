//go:build linux

// Package sandbox runs untrusted app code isolated on a Linux machine, with
// the same kernel features container runtimes use, written out so each one
// is visible (M6):
//
//   - its own Linux user per app, so it cannot read Haven's files or
//     another app's;
//   - namespaces: its own process tree (it sees only itself), its own
//     mounts, hostname and IPC;
//   - a private root filesystem: system folders read-only, the app's own
//     folders read-write, a private /tmp and /dev, and nothing else (the
//     control plane's data, /etc/haven and other apps do not exist inside);
//   - no_new_privs, so no setuid program can raise its privileges;
//   - cgroup v2 limits on memory, processes and CPU, where available;
//   - firewall rules by user (firewall.go): a running app opens no outgoing
//     connection at all; a build may reach the internet but never the cloud
//     metadata address or a private network.
//
// The agent (root) starts /proc/self/exe as "haven-sandbox-init" in new
// namespaces. That init builds the root, drops to the app's user, starts the
// app as its child, passes on stop signals and reaps orphans, which is what
// tini or Docker's --init do for PID 1.
package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"

	"github.com/Kanchi11/haven/internal/oci"
)

// InitName is argv[0] of the init process.
const InitName = "haven-sandbox-init"

const specEnv = "HAVEN_SANDBOX_SPEC"

// Config says how to isolate one process.
type Config struct {
	UID, GID int
	Hostname string
	// Writable folders, mounted read-write at the same path inside (so
	// paths baked in at build time, such as a virtualenv's, still work).
	Writable []string
	// ReadOnly folders, mounted read-only at the same path (a running
	// app's own code: it cannot change itself).
	ReadOnly []string
	// Hide is mounted over with an empty read-only folder, in case it lies
	// under a system folder that is visible (/etc/haven).
	Hide []string
	// RootBase is an existing, empty folder where the private root is
	// assembled (inside the new mount namespace, so the host never sees it).
	RootBase string
	// Cgroup, if set, is a cgroup v2 folder the process starts in.
	Cgroup string
	// Rootfs, if set, is an unpacked container image that becomes the whole
	// root filesystem (read-only) instead of the host's system folders.
	Rootfs string
	// Mounts are extra folders, mounted at a different path inside (an
	// image app's data folder at /data).
	Mounts []Mount
	// Scratch are folders of the image that get an empty, private,
	// memory-backed folder owned by the app on every start (64 MiB each,
	// counted in the app's memory limit). Their paths are resolved inside
	// the image, so a link in the image cannot aim one at the host.
	Scratch []string
	// NewNet gives the copy its own network namespace (see Net); the app
	// starts only after Proceed.
	NewNet bool
}

// Mount puts Src at Dst inside the sandbox.
type Mount struct {
	Src, Dst string
	ReadOnly bool
}

type spec struct {
	Config
	Dir  string
	Argv []string
	Env  []string
}

// systemDirs are visible read-only; anything missing on this machine is
// skipped. /bin, /lib and /sbin are often links into /usr, and are kept as
// links.
var systemDirs = []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/lib32", "/etc", "/run/systemd/resolve"}

// Command returns a command that runs argv in dir, isolated by cfg. Its
// process is the sandbox's init; signal its process group to stop the app.
func Command(cfg Config, dir string, argv []string, env []string) (*exec.Cmd, error) {
	if cfg.UID <= 0 || cfg.GID <= 0 {
		return nil, errors.New("sandbox: refusing to run apps as root")
	}
	if cfg.RootBase == "" {
		return nil, errors.New("sandbox: no RootBase")
	}
	sp, err := json.Marshal(spec{Config: cfg, Dir: dir, Argv: argv, Env: env})
	if err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := &exec.Cmd{Path: self, Args: []string{InitName}, Env: []string{specEnv + "=" + string(sp)}}
	flags := uintptr(syscall.CLONE_NEWPID | syscall.CLONE_NEWNS | syscall.CLONE_NEWUTS | syscall.CLONE_NEWIPC)
	if cfg.NewNet {
		flags |= syscall.CLONE_NEWNET
		r, w, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		cmd.ExtraFiles = []*os.File{r} // fd 3 in the init: one byte means go
		waiting.Store(cmd, w)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: flags,
		Setpgid:    true,
		// Not Pdeathsig: in Go it fires when the starting thread exits,
		// which can happen at any time. A restarted agent reaps what an
		// old one left running instead.
	}
	if cfg.Cgroup != "" {
		fd, err := syscall.Open(cfg.Cgroup, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
		if err != nil {
			return nil, fmt.Errorf("sandbox: cgroup: %w", err)
		}
		cmd.SysProcAttr.UseCgroupFD, cmd.SysProcAttr.CgroupFD = true, fd // closed by Release
	}
	return cmd, nil
}

// Release frees what Command opened for cmd, once it has started (or failed to).
func Release(cmd *exec.Cmd) {
	if a := cmd.SysProcAttr; a != nil && a.UseCgroupFD {
		syscall.Close(a.CgroupFD)
		a.UseCgroupFD = false
	}
	for _, f := range cmd.ExtraFiles {
		f.Close() // the init has its own copy
	}
	cmd.ExtraFiles = nil
}

// Abandon releases a NewNet command that will never Proceed.
func Abandon(cmd *exec.Cmd) {
	if w, ok := waiting.LoadAndDelete(cmd); ok {
		w.(*os.File).Close()
	}
}

// MaybeInit runs the sandbox init when this process was started as one, and
// never returns then. Programs that start sandboxes call it first thing in
// main (and tests in TestMain).
func MaybeInit() {
	if len(os.Args) == 0 || os.Args[0] != InitName {
		return
	}
	code, err := initMain()
	if err != nil {
		fmt.Fprintf(os.Stderr, "haven sandbox: %v\n", err)
		os.Exit(125)
	}
	os.Exit(code)
}

func initMain() (int, error) {
	// prctl settings belong to a thread, and a child inherits its parent
	// thread's: stay on one thread from setting no_new_privs to starting
	// the app.
	goruntime.LockOSThread()
	var sp spec
	if err := json.Unmarshal([]byte(os.Getenv(specEnv)), &sp); err != nil {
		return 0, fmt.Errorf("bad spec: %w", err)
	}
	os.Unsetenv(specEnv)
	if err := buildRoot(sp); err != nil {
		return 0, err
	}
	if err := syscall.Sethostname([]byte(sp.Hostname)); err != nil {
		return 0, fmt.Errorf("hostname: %w", err)
	}
	if sp.NewNet { // wait until the agent has wired the network
		go_ := os.NewFile(3, "go")
		b := make([]byte, 1)
		if n, _ := go_.Read(b); n != 1 {
			return 0, errors.New("the network was not set up")
		}
		go_.Close()
	}
	// No program started from here can gain privileges (setuid bits, file
	// capabilities). Inherited by the app.
	if _, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, 38 /* PR_SET_NO_NEW_PRIVS */, 1, 0); e != 0 {
		return 0, fmt.Errorf("no_new_privs: %v", e)
	}
	// Find the program on the app's PATH, not this init's (it has none).
	for _, kv := range sp.Env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			os.Setenv("PATH", v)
		}
	}
	// The app's output pipes were made by root. Programs that reopen them
	// by name (nginx logs to /dev/stderr, which is /proc/self/fd/2) need to
	// own them, as runc arranges for containers. Each copy has pipes of its
	// own; anything else (a terminal, /dev/null, a socket) is left alone.
	for fd := 0; fd <= 2; fd++ {
		var st syscall.Stat_t
		if syscall.Fstat(fd, &st) == nil && st.Mode&syscall.S_IFMT == syscall.S_IFIFO {
			if err := syscall.Fchown(fd, sp.UID, sp.GID); err != nil {
				return 0, fmt.Errorf("hand fd %d to the app: %w", fd, err)
			}
		}
	}
	cmd := exec.Command(sp.Argv[0], sp.Argv[1:]...)
	cmd.Dir, cmd.Env = sp.Dir, sp.Env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: uint32(sp.UID), Gid: uint32(sp.GID), Groups: []uint32{}},
		Setpgid:    true,
	}
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start: %w", err)
	}
	main := cmd.Process.Pid
	go func() {
		for s := range sigs { // pass stop signals on to the app's whole group
			syscall.Kill(-main, s.(syscall.Signal))
		}
	}()
	// Reap every child (orphans re-parent to us, PID 1) until the app exits;
	// then exiting ends the namespace, which kills whatever is left.
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, 0, nil)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return 0, fmt.Errorf("wait: %w", err)
		}
		if pid != main {
			continue
		}
		switch {
		case ws.Exited():
			return ws.ExitStatus(), nil
		case ws.Signaled():
			return 128 + int(ws.Signal()), nil
		}
	}
}

// buildRoot assembles the private root and moves into it.
func buildRoot(sp spec) error {
	// Mount changes stay in this namespace.
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make mounts private: %w", err)
	}
	root := sp.RootBase
	if sp.Rootfs != "" {
		return imageRoot(sp, root)
	}
	if err := syscall.Mount("tmpfs", root, "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=0755,size=16m"); err != nil {
		return fmt.Errorf("root tmpfs: %w", err)
	}
	for _, d := range systemDirs {
		fi, err := os.Lstat(d)
		if err != nil {
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(d)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(root+d), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(target, root+d); err != nil {
				return err
			}
			continue
		}
		if err := bind(d, root+d, true); err != nil {
			return err
		}
	}
	// A private /tmp first: writable folders may lie under it and are
	// bound on top.
	if err := os.MkdirAll(root+"/tmp", 0o1777); err != nil {
		return err
	}
	if err := syscall.Mount("tmpfs", root+"/tmp", "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=1777,size=256m"); err != nil {
		return fmt.Errorf("tmp: %w", err)
	}
	for _, d := range sp.Writable {
		if err := bind(d, root+d, false); err != nil {
			return err
		}
	}
	for _, d := range sp.ReadOnly {
		if err := bind(d, root+d, true); err != nil {
			return err
		}
	}
	for _, d := range sp.Hide {
		if _, err := os.Stat(root + d); err == nil {
			if err := syscall.Mount("tmpfs", root+d, "tmpfs", syscall.MS_RDONLY|syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, "size=4k,mode=0555"); err != nil {
				return fmt.Errorf("hide %s: %w", d, err)
			}
		}
	}
	if err := makeDev(root + "/dev"); err != nil {
		return err
	}
	if err := os.MkdirAll(root+"/proc", 0o555); err != nil {
		return err
	}
	// A fresh /proc shows only this process tree (the new PID namespace).
	if err := syscall.Mount("proc", root+"/proc", "proc", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, ""); err != nil {
		return fmt.Errorf("proc: %w", err)
	}
	return enter(root)
}

// imageRoot makes an unpacked image the root: read-only, with a private
// /tmp, /dev and /proc, and the extra mounts (its data folder).
func imageRoot(sp spec, root string) error {
	if err := bind(sp.Rootfs, root, true); err != nil {
		return err
	}
	if err := syscall.Mount("tmpfs", root+"/tmp", "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=1777,size=256m"); err != nil {
		return fmt.Errorf("tmp: %w", err)
	}
	if err := makeDev(root + "/dev"); err != nil {
		return err
	}
	if err := syscall.Mount("proc", root+"/proc", "proc", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, ""); err != nil {
		return fmt.Errorf("proc: %w", err)
	}
	for _, m := range sp.Mounts {
		dst, err := inImage(root, m.Dst)
		if err == nil {
			err = bindAt(m.Src, dst, m.ReadOnly)
		}
		if err != nil {
			return err
		}
	}
	for _, s := range sp.Scratch {
		dst, err := inImage(root, s)
		if err != nil {
			return err
		}
		opts := fmt.Sprintf("mode=0755,size=64m,uid=%d,gid=%d", sp.UID, sp.GID)
		if err := syscall.Mount("tmpfs", dst, "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, opts); err != nil {
			return fmt.Errorf("scratch %s: %w", s, err)
		}
	}
	return enter(root)
}

// bindAt is bind into a mount point that must already exist (an image's
// read-only root cannot grow new folders).
func bindAt(src, dst string, ro bool) error {
	if fi, err := os.Stat(dst); err != nil || !fi.IsDir() {
		return fmt.Errorf("mount point %s missing in the image", dst)
	}
	if err := syscall.Mount(src, dst, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		return fmt.Errorf("bind %s: %w", src, err)
	}
	flags := uintptr(syscall.MS_BIND | syscall.MS_REMOUNT | syscall.MS_NOSUID | syscall.MS_NODEV)
	if ro {
		flags |= syscall.MS_RDONLY
	}
	return syscall.Mount("", dst, "", flags, "")
}

// enter makes root the process's root and drops the host's from view. It
// uses pivot_root(".", ".") as runc does: no folder is needed inside the new
// root to hold the old one, so a read-only root works.
func enter(root string) error {
	if err := os.Chdir(root); err != nil {
		return err
	}
	if err := syscall.PivotRoot(".", "."); err != nil {
		return fmt.Errorf("pivot_root: %w", err)
	}
	// The old root is now stacked on top of the new one; detaching it
	// leaves only the new root.
	if err := syscall.Unmount(".", syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("drop old root: %w", err)
	}
	return os.Chdir("/")
}

// bind mounts src at dst; read-only binds are also nosuid and nodev.
func bind(src, dst string, ro bool) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	if err := syscall.Mount(src, dst, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		return fmt.Errorf("bind %s: %w", src, err)
	}
	flags := uintptr(syscall.MS_BIND | syscall.MS_REMOUNT | syscall.MS_NOSUID | syscall.MS_NODEV)
	if ro {
		flags |= syscall.MS_RDONLY
	}
	if err := syscall.Mount("", dst, "", flags, ""); err != nil {
		return fmt.Errorf("remount %s: %w", src, err)
	}
	return nil
}

// makeDev gives the sandbox a minimal /dev: the few harmless devices
// programs expect, and nothing else (no disks, no /dev/mem).
func makeDev(dev string) error {
	if err := os.MkdirAll(dev, 0o755); err != nil {
		return err
	}
	if err := syscall.Mount("tmpfs", dev, "tmpfs", syscall.MS_NOSUID|syscall.MS_NOEXEC, "mode=0755,size=64k"); err != nil {
		return fmt.Errorf("dev: %w", err)
	}
	for _, d := range []string{"null", "zero", "full", "random", "urandom", "tty"} {
		f, err := os.Create(dev + "/" + d)
		if err != nil {
			return err
		}
		f.Close()
		if err := syscall.Mount("/dev/"+d, dev+"/"+d, "", syscall.MS_BIND, ""); err != nil {
			return fmt.Errorf("dev %s: %w", d, err)
		}
	}
	for name, target := range map[string]string{"fd": "/proc/self/fd", "stdin": "/proc/self/fd/0", "stdout": "/proc/self/fd/1", "stderr": "/proc/self/fd/2"} {
		if err := os.Symlink(target, dev+"/"+name); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dev+"/shm", 0o1777); err != nil {
		return err
	}
	return syscall.Mount("tmpfs", dev+"/shm", "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=1777,size=64m")
}

// ErrUnsupported says this machine cannot isolate apps.
var ErrUnsupported = errors.New("sandbox: needs Linux and root")

// Supported reports whether this process can create sandboxes.
func Supported() error {
	if os.Geteuid() != 0 {
		return ErrUnsupported
	}
	return nil
}

// inImage resolves name inside an image's root as if the root were "/",
// following links only within the image, and checks that it is a folder.
// Mounting onto the path as written would follow a link like /var/run ->
// /run out of the image and onto the host's own folder.
func inImage(root, name string) (string, error) {
	p, err := oci.SecureJoin(root, name)
	if err != nil {
		return "", fmt.Errorf("%s in the image: %w", name, err)
	}
	fi, err := os.Lstat(p)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("%s is not a folder in the image", name)
	}
	return p, nil
}
