// Package vfs implements the GoOS virtual filesystem: an in-memory node tree,
// /proc pseudo-files, and persistence in the GOOSIMG1 disk-image format.
//
// A corrupt image is never silently overwritten: on a load error,
// the original is preserved as <img>.corrupt and the error is returned.
package vfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/solid-spoon/goos/internal/kernel"
)

// RAMKB is the per-process RAM size in KiB. It mirrors vm.RAMSize/1024
// to avoid importing vm and creating an import cycle.
const RAMKB = vmRAMKB

// vmRAMKB is 64 KiB per process, matching vm.RAMSize.
const vmRAMKB = 64

// VNode is a node in the VFS tree (a file or directory).
type VNode struct {
	Name     string
	IsDir    bool
	Mode     string
	ModTime  time.Time
	Data     []byte
	Children map[string]*VNode
}

// ProcSource provides process data for /proc.
type ProcSource interface {
	ProcCount() int
}

// VFSService is a filesystem with optional persistence to disk.img.
type VFSService struct {
	mu        sync.RWMutex
	root      *VNode
	imgPath   string
	bootTime  time.Time
	loadErr   error // image load error from startup, if any
	loadErrMu sync.RWMutex

	procSrcMu sync.RWMutex
	procSrc   ProcSource
}

// NewVFSService creates a filesystem and attempts to load the image at imgPath.
// If the image is corrupt, it is renamed to <img>.corrupt.
// The error is returned to the caller, which decides whether to start
// with an empty filesystem; the original image remains preserved.
func NewVFSService(imgPath string) (*VFSService, error) {
	v := NewEmpty()
	v.imgPath = imgPath
	if _, statErr := os.Stat(imgPath); statErr == nil {
		if err := v.loadImageLocked(); err != nil {
			backup := imgPath + ".corrupt"
			_ = os.Rename(imgPath, backup)
			v.setLoadErr(fmt.Errorf("corrupt disk image (backed up to %s): %w", backup, err))
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		// Report stat failures other than a missing image, such as permission errors.
		v.setLoadErr(fmt.Errorf("disk image stat failed: %w", statErr))
	}
	return v, v.LoadError()
}

// NewEmpty creates an initialized in-memory filesystem without an image.
func NewEmpty() *VFSService {
	now := time.Now()
	root := &VNode{Name: "/", IsDir: true, Mode: "drwxr-xr-x", ModTime: now, Children: make(map[string]*VNode)}
	v := &VFSService{root: root, bootTime: now}
	v.initTree(now)
	return v
}

func (v *VFSService) setLoadErr(err error) {
	v.loadErrMu.Lock()
	defer v.loadErrMu.Unlock()
	v.loadErr = err
}

// LoadError returns the startup image-load error, or nil if loading succeeded.
func (v *VFSService) LoadError() error {
	v.loadErrMu.RLock()
	defer v.loadErrMu.RUnlock()
	return v.loadErr
}

// SetBootTime sets the boot time reported by /proc/uptime.
func (v *VFSService) SetBootTime(t time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.bootTime = t
}

// SetProcSource sets the process data source for /proc/meminfo.
func (v *VFSService) SetProcSource(ps ProcSource) {
	v.procSrcMu.Lock()
	defer v.procSrcMu.Unlock()
	v.procSrc = ps
}

func (v *VFSService) initTree(now time.Time) {
	for _, d := range []string{"/bin", "/etc", "/home", "/home/user", "/tmp", "/proc"} {
		_ = v.mkdirLocked(d, "drwxr-xr-x", now)
	}
	_ = v.writeFileLocked("/etc/motd", []byte("Welcome to GoOS microkernel terminal!\nType 'help' or 'edit /home/user/demo.asm'.\n"), "-rw-r--r--", now)
	_ = v.writeFileLocked("/etc/hostname", []byte("goos-box\n"), "-rw-r--r--", now)
}

// InitSamplePrograms places the sample source and assembled binary in the VFS.
// Existing files are preserved so user edits survive reboots.
// Called from main after assembly; the assembler is passed in externally
// so vfs does not depend on the asm package.
func (v *VFSService) InitSamplePrograms(sampleASM string, sumBin []byte) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()
	seed := func(p string, data []byte, mode string) {
		if _, err := v.walkLocked(p); err == nil {
			return
		}
		_ = v.writeFileLocked(p, data, mode, now)
	}
	seed("/home/user/demo.asm", []byte(sampleASM), "-rw-r--r--")
	seed("/bin/sum10.bin", sumBin, "-rwxr-xr-x")
}

func cleanVPath(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

// isProcPath reports whether p is /proc or a path inside it.
func isProcPath(p string) bool {
	return p == "/proc" || strings.HasPrefix(p, "/proc/")
}

func (v *VFSService) walkLocked(p string) (*VNode, error) {
	p = cleanVPath(p)
	if p == "/" {
		return v.root, nil
	}
	cur := v.root
	for _, part := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		if !cur.IsDir {
			return nil, fmt.Errorf("not a directory: %s", p)
		}
		nxt, ok := cur.Children[part]
		if !ok {
			return nil, fmt.Errorf("no such file or directory: %s", p)
		}
		cur = nxt
	}
	return cur, nil
}

func (v *VFSService) mkdirLocked(p, mode string, now time.Time) error {
	p = cleanVPath(p)
	if p == "/" {
		return nil
	}
	parentPath, base := path.Split(p)
	parent, err := v.walkLocked(parentPath)
	if err != nil {
		return err
	}
	if !parent.IsDir {
		return fmt.Errorf("not a directory: %s", parentPath)
	}
	if _, exists := parent.Children[base]; exists {
		return nil
	}
	parent.Children[base] = &VNode{
		Name:     base,
		IsDir:    true,
		Mode:     mode,
		ModTime:  now,
		Children: make(map[string]*VNode),
	}
	return nil
}

func (v *VFSService) writeFileLocked(p string, data []byte, mode string, now time.Time) error {
	p = cleanVPath(p)
	if isProcPath(p) {
		return errors.New("/proc is read-only")
	}
	parentPath, base := path.Split(p)
	parent, err := v.walkLocked(parentPath)
	if err != nil {
		return err
	}
	if !parent.IsDir {
		return fmt.Errorf("not a directory: %s", parentPath)
	}
	cp := append([]byte(nil), data...)
	if existing, ok := parent.Children[base]; ok {
		if existing.IsDir {
			return fmt.Errorf("%s is a directory", p)
		}
		existing.Data = cp
		existing.ModTime = now
		return nil
	}
	parent.Children[base] = &VNode{
		Name:    base,
		IsDir:   false,
		Mode:    mode,
		ModTime: now,
		Data:    cp,
	}
	return nil
}

func (v *VFSService) readProcLocked(p string) ([]byte, bool) {
	switch p {
	case "/proc/uptime":
		up := time.Since(v.bootTime).Seconds()
		return []byte(fmt.Sprintf("%.2f\n", up)), true
	case "/proc/cpuinfo":
		return []byte("arch        : goos-virtual-8reg\nregisters   : R0..R7, IP, SP\nquantum     : 100 ticks\n"), true
	case "/proc/meminfo":
		var procs int
		func() {
			v.procSrcMu.RLock()
			defer v.procSrcMu.RUnlock()
			if v.procSrc != nil {
				procs = v.procSrc.ProcCount()
			}
		}()
		usedKB := procs * RAMKB
		return []byte(fmt.Sprintf("ProcRAMUsed : %d kB (%d procs)\nMaxProcRAM  : %d kB\n", usedKB, procs, RAMKB)), true
	default:
		return nil, false
	}
}

// ReadFile reads a file or /proc pseudo-file.
func (v *VFSService) ReadFile(p string) ([]byte, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	p = cleanVPath(p)
	if b, ok := v.readProcLocked(p); ok {
		return b, nil
	}
	n, err := v.walkLocked(p)
	if err != nil {
		return nil, err
	}
	if n.IsDir {
		return nil, fmt.Errorf("%s is a directory", p)
	}
	return append([]byte(nil), n.Data...), nil
}

// WriteFile writes a file, optionally appending to it.
func (v *VFSService) WriteFile(p string, data []byte, appendMode bool) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	p = cleanVPath(p)
	now := time.Now()
	if appendMode {
		if cur, err := v.walkLocked(p); err == nil && !cur.IsDir {
			merged := append(append([]byte(nil), cur.Data...), data...)
			return v.writeFileLocked(p, merged, cur.Mode, now)
		}
	}
	return v.writeFileLocked(p, data, "-rw-r--r--", now)
}

// Mkdir creates a directory.
func (v *VFSService) Mkdir(p string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.mkdirLocked(p, "drwxr-xr-x", time.Now())
}

// Remove deletes a file or empty directory.
func (v *VFSService) Remove(p string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	p = cleanVPath(p)
	if p == "/" || isProcPath(p) {
		return errors.New("cannot remove protected path")
	}
	parentPath, base := path.Split(p)
	parent, err := v.walkLocked(parentPath)
	if err != nil {
		return err
	}
	target, ok := parent.Children[base]
	if !ok {
		return fmt.Errorf("no such file or directory: %s", p)
	}
	if target.IsDir && len(target.Children) > 0 {
		return fmt.Errorf("directory not empty: %s", p)
	}
	delete(parent.Children, base)
	return nil
}

// IsDir reports whether p exists and is a directory.
func (v *VFSService) IsDir(p string) (bool, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	n, err := v.walkLocked(cleanVPath(p))
	if err != nil {
		return false, err
	}
	return n.IsDir, nil
}

// ListDir returns directory contents or a single entry for a file.
func (v *VFSService) ListDir(p string) ([]string, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	p = cleanVPath(p)
	if p == "/proc" {
		return []string{"cpuinfo", "meminfo", "uptime"}, nil
	}
	n, err := v.walkLocked(p)
	if err != nil {
		return nil, err
	}
	if !n.IsDir {
		return []string{fmt.Sprintf("%s %6d %s", n.Mode, len(n.Data), n.Name)}, nil
	}
	names := make([]string, 0, len(n.Children))
	for name := range n.Children {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		ch := n.Children[name]
		sz := len(ch.Data)
		suffix := ""
		if ch.IsDir {
			suffix = "/"
		}
		out = append(out, fmt.Sprintf("%s %6d %s%s", ch.Mode, sz, name, suffix))
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Disk image format: magic, uint32 entry count, then
// [pathLen u32][path][flags u8][modeLen u32][mode][dataLen u32][data].
// ---------------------------------------------------------------------------

const diskMagic = "GOOSIMG1"

type diskEntry struct {
	path  string
	isDir bool
	mode  string
	data  []byte
}

func (v *VFSService) collectEntriesLocked(n *VNode, curPath string, out *[]diskEntry) {
	if curPath != "/" && !isProcPath(curPath) {
		*out = append(*out, diskEntry{
			path:  curPath,
			isDir: n.IsDir,
			mode:  n.Mode,
			data:  append([]byte(nil), n.Data...),
		})
	}
	if !n.IsDir {
		return
	}
	keys := make([]string, 0, len(n.Children))
	for k := range n.Children {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		childPath := path.Join(curPath, k)
		if curPath == "/" {
			childPath = "/" + k
		}
		v.collectEntriesLocked(n.Children[k], childPath, out)
	}
}

// SaveImage writes the filesystem to the disk image.
func (v *VFSService) SaveImage() error {
	v.mu.RLock()
	var entries []diskEntry
	v.collectEntriesLocked(v.root, "/", &entries)
	imgPath := v.imgPath
	v.mu.RUnlock()

	if imgPath == "" {
		return errors.New("no disk image configured")
	}

	var buf bytes.Buffer
	buf.WriteString(diskMagic)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(entries)))
	for _, e := range entries {
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(e.path)))
		buf.WriteString(e.path)
		var flag byte
		if e.isDir {
			flag = 1
		}
		buf.WriteByte(flag)
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(e.mode)))
		buf.WriteString(e.mode)
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(e.data)))
		buf.Write(e.data)
	}
	// Persist atomically: write a temp file in the destination directory, sync it,
	// then rename over the old image so a crash never leaves a half-written disk.
	tmp, err := os.CreateTemp(filepath.Dir(imgPath), "."+filepath.Base(imgPath)+".tmp-*")
	if err != nil {
		return fmt.Errorf("save disk image: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("save disk image: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("save disk image: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("save disk image: %w", err)
	}
	if err := os.Rename(tmpName, imgPath); err != nil {
		cleanup()
		return fmt.Errorf("save disk image: %w", err)
	}
	// Best-effort directory sync so the rename itself is durable.
	if dir, err := os.Open(filepath.Dir(imgPath)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func (v *VFSService) loadImageLocked() error {
	raw, err := os.ReadFile(v.imgPath)
	if err != nil {
		return err
	}
	if len(raw) < len(diskMagic)+4 || string(raw[:len(diskMagic)]) != diskMagic {
		return errors.New("invalid disk image header")
	}
	off := len(diskMagic)
	count := int(binary.LittleEndian.Uint32(raw[off : off+4]))
	off += 4
	now := time.Now()
	for i := 0; i < count; i++ {
		if off+4 > len(raw) {
			return io.ErrUnexpectedEOF
		}
		pLen := int(binary.LittleEndian.Uint32(raw[off : off+4]))
		off += 4
		if off+pLen+1 > len(raw) {
			return io.ErrUnexpectedEOF
		}
		p := string(raw[off : off+pLen])
		off += pLen
		isDir := raw[off] == 1
		off++

		if off+4 > len(raw) {
			return io.ErrUnexpectedEOF
		}
		mLen := int(binary.LittleEndian.Uint32(raw[off : off+4]))
		off += 4
		if off+mLen+4 > len(raw) {
			return io.ErrUnexpectedEOF
		}
		mode := string(raw[off : off+mLen])
		off += mLen

		dLen := int(binary.LittleEndian.Uint32(raw[off : off+4]))
		off += 4
		if off+dLen > len(raw) {
			return io.ErrUnexpectedEOF
		}
		data := raw[off : off+dLen]
		off += dLen

		if isDir {
			_ = v.mkdirLocked(p, mode, now)
		} else {
			_ = v.writeFileLocked(p, data, mode, now)
		}
	}
	return nil
}

// Name implements kernel.Module.
func (v *VFSService) Name() string { return "vfs" }

// Run processes messages for the VFS module and implements kernel.Module.
func (v *VFSService) Run(ctx context.Context, k *kernel.Kernel, in <-chan kernel.Message) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg := <-in:
			switch msg.Action {
			case "read":
				p, _ := msg.Payload.(string)
				b, err := v.ReadFile(p)
				if err != nil {
					kernel.ReplyErr(msg, err)
				} else {
					kernel.ReplyOK(msg, b)
				}
			case "write":
				req, _ := msg.Payload.(map[string]any)
				p, _ := req["path"].(string)
				data, _ := req["data"].([]byte)
				app, _ := req["append"].(bool)
				if err := v.WriteFile(p, data, app); err != nil {
					kernel.ReplyErr(msg, err)
				} else {
					kernel.ReplyOK(msg, true)
				}
			case "mkdir":
				p, _ := msg.Payload.(string)
				if err := v.Mkdir(p); err != nil {
					kernel.ReplyErr(msg, err)
				} else {
					kernel.ReplyOK(msg, true)
				}
			case "rm":
				p, _ := msg.Payload.(string)
				if err := v.Remove(p); err != nil {
					kernel.ReplyErr(msg, err)
				} else {
					kernel.ReplyOK(msg, true)
				}
			case "ls":
				p, _ := msg.Payload.(string)
				list, err := v.ListDir(p)
				if err != nil {
					kernel.ReplyErr(msg, err)
				} else {
					kernel.ReplyOK(msg, list)
				}
			case "isdir":
				p, _ := msg.Payload.(string)
				isDir, err := v.IsDir(p)
				if err != nil {
					kernel.ReplyErr(msg, err)
				} else {
					kernel.ReplyOK(msg, isDir)
				}
			case "sync":
				if err := v.SaveImage(); err != nil {
					kernel.ReplyErr(msg, err)
				} else {
					kernel.ReplyOK(msg, true)
				}
			default:
				kernel.ReplyErr(msg, fmt.Errorf("vfs: unknown action %q", msg.Action))
			}
		}
	}
}
