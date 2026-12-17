package vfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeProc is a stub data source for /proc/meminfo.
type fakeProc struct{ n int }

func (f fakeProc) ProcCount() int { return f.n }

func TestCRUDRoundTrip(t *testing.T) {
	v := NewEmpty()

	if err := v.WriteFile("/home/user/a.txt", []byte("hello"), false); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	b, err := v.ReadFile("/home/user/a.txt")
	if err != nil || string(b) != "hello" {
		t.Fatalf("ReadFile want 'hello', got %q err=%v", b, err)
	}

	// Overwrite.
	if err := v.WriteFile("/home/user/a.txt", []byte("bye"), false); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	b, _ = v.ReadFile("/home/user/a.txt")
	if string(b) != "bye" {
		t.Fatalf("after overwrite want 'bye', got %q", b)
	}

	// Append.
	if err := v.WriteFile("/home/user/a.txt", []byte("!"), true); err != nil {
		t.Fatalf("append: %v", err)
	}
	b, _ = v.ReadFile("/home/user/a.txt")
	if string(b) != "bye!" {
		t.Fatalf("after append want 'bye!', got %q", b)
	}

	if err := v.Mkdir("/home/user/dir"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := v.WriteFile("/home/user/dir/b.txt", []byte("world"), false); err != nil {
		t.Fatalf("WriteFile nested: %v", err)
	}
	b, err = v.ReadFile("/home/user/dir/b.txt")
	if err != nil || string(b) != "world" {
		t.Fatalf("nested read want 'world', got %q err=%v", b, err)
	}

	if err := v.Remove("/home/user/a.txt"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := v.ReadFile("/home/user/a.txt"); err == nil {
		t.Fatal("ReadFile after Remove should fail")
	}
}

func TestListDir(t *testing.T) {
	v := NewEmpty()
	_ = v.WriteFile("/home/user/x.txt", []byte("1"), false)
	_ = v.WriteFile("/home/user/y.txt", []byte("2"), false)

	entries, err := v.ListDir("/home/user")
	if err != nil {
		t.Fatalf("ListDir: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("want 2 entries, got %d: %v", len(entries), entries)
	}
	// Entries are sorted by name.
	if !strings.Contains(entries[0], "x.txt") || !strings.Contains(entries[1], "y.txt") {
		t.Fatalf("entries not sorted: %v", entries)
	}

	// Listing a file returns one entry with its size.
	one, err := v.ListDir("/home/user/x.txt")
	if err != nil || len(one) != 1 || !strings.Contains(one[0], "x.txt") {
		t.Fatalf("ListDir(file) want 1 entry, got %v err=%v", one, err)
	}

	// The root contains the system directories.
	root, err := v.ListDir("/")
	if err != nil {
		t.Fatalf("ListDir(/): %v", err)
	}
	found := false
	for _, e := range root {
		if strings.Contains(e, "home/") {
			found = true
		}
	}
	if !found {
		t.Fatalf("root listing should contain home/, got %v", root)
	}
}

func TestListDirMissing(t *testing.T) {
	v := NewEmpty()
	if _, err := v.ListDir("/no/such/dir"); err == nil {
		t.Fatal("ListDir on missing path should error")
	}
}

func TestProcFiles(t *testing.T) {
	v := NewEmpty()
	v.SetBootTime(time.Now().Add(-time.Second))
	v.SetProcSource(fakeProc{n: 3})

	up, err := v.ReadFile("/proc/uptime")
	if err != nil {
		t.Fatalf("/proc/uptime: %v", err)
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(string(up)), 64)
	if err != nil || f < 0 {
		t.Fatalf("uptime should be a float >= 0, got %q err=%v", up, err)
	}

	cpu, err := v.ReadFile("/proc/cpuinfo")
	if err != nil || !strings.Contains(string(cpu), "goos-virtual-8reg") {
		t.Fatalf("/proc/cpuinfo wrong: %q err=%v", cpu, err)
	}

	mem, err := v.ReadFile("/proc/meminfo")
	if err != nil {
		t.Fatalf("/proc/meminfo: %v", err)
	}
	// 3 processes * 64 KiB = 192 KiB.
	if !strings.Contains(string(mem), "192 kB") || !strings.Contains(string(mem), "3 procs") {
		t.Fatalf("/proc/meminfo want 192 kB / 3 procs, got %q", mem)
	}

	// /proc is read-only.
	if err := v.WriteFile("/proc/x", []byte("y"), false); err == nil {
		t.Fatal("write to /proc should fail")
	}
	// Protected paths cannot be removed.
	if err := v.Remove("/"); err == nil {
		t.Fatal("remove / should fail")
	}
	if err := v.Remove("/proc/uptime"); err == nil {
		t.Fatal("remove /proc/* should fail")
	}
}

func TestProtectedAndErrors(t *testing.T) {
	v := NewEmpty()

	if _, err := v.ReadFile("/no/such/file"); err == nil {
		t.Fatal("ReadFile missing should error")
	}
	if _, err := v.ReadFile("/etc"); err == nil {
		t.Fatal("ReadFile on directory should error")
	}
	// A non-empty directory cannot be removed.
	if err := v.Remove("/etc"); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("remove non-empty dir should error, got %v", err)
	}
	// Mkdir is not recursive; the parent directory must exist.
	if err := v.Mkdir("/tmp/a/b"); err == nil {
		t.Fatal("Mkdir with missing parent should error")
	}
	// Repeating Mkdir is idempotent.
	if err := v.Mkdir("/tmp/a"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := v.Mkdir("/tmp/a"); err != nil {
		t.Fatalf("Mkdir existing should be idempotent: %v", err)
	}
	// An empty directory can be removed.
	if err := v.Remove("/tmp/a"); err != nil {
		t.Fatalf("Remove empty dir: %v", err)
	}
}

func TestProcoutNameIsNotProtectedProcPath(t *testing.T) {
	img := filepath.Join(t.TempDir(), "disk.img")
	v, err := NewVFSService(img)
	if err != nil {
		t.Fatalf("NewVFSService: %v", err)
	}
	// A top-level file whose name merely starts with /proc is a normal user path.
	if err := v.WriteFile("/procout", []byte("keep"), false); err != nil {
		t.Fatalf("write /procout: %v", err)
	}
	if err := v.SaveImage(); err != nil {
		t.Fatalf("SaveImage: %v", err)
	}
	v2, err := NewVFSService(img)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	b, err := v2.ReadFile("/procout")
	if err != nil || string(b) != "keep" {
		t.Fatalf("/procout should persist, got %q err=%v", b, err)
	}
	if err := v2.Remove("/procout"); err != nil {
		t.Fatalf("remove /procout: %v", err)
	}
	// The real /proc tree remains protected.
	if err := v2.WriteFile("/proc/new", []byte("x"), false); err == nil {
		t.Fatal("write under /proc should fail")
	}
	if err := v2.Remove("/proc/uptime"); err == nil {
		t.Fatal("remove under /proc should fail")
	}
}

func TestPersistenceRoundTrip(t *testing.T) {
	img := filepath.Join(t.TempDir(), "disk.img")
	v, err := NewVFSService(img)
	if err != nil {
		t.Fatalf("NewVFSService (fresh): %v", err)
	}
	_ = v.WriteFile("/home/user/a.txt", []byte("hello"), false)
	_ = v.Mkdir("/home/user/dir")
	_ = v.WriteFile("/home/user/dir/b.txt", []byte("world"), false)
	_ = v.WriteFile("/etc/custom", []byte("cfg"), false)
	if err := v.SaveImage(); err != nil {
		t.Fatalf("SaveImage: %v", err)
	}

	v2, err := NewVFSService(img)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	b, err := v2.ReadFile("/home/user/a.txt")
	if err != nil || string(b) != "hello" {
		t.Fatalf("reload a.txt want 'hello', got %q err=%v", b, err)
	}
	b, err = v2.ReadFile("/home/user/dir/b.txt")
	if err != nil || string(b) != "world" {
		t.Fatalf("reload dir/b.txt want 'world', got %q err=%v", b, err)
	}
	b, err = v2.ReadFile("/etc/custom")
	if err != nil || string(b) != "cfg" {
		t.Fatalf("reload /etc/custom want 'cfg', got %q err=%v", b, err)
	}
	// /proc is not persisted and is regenerated on load.
	if _, err := v2.ReadFile("/proc/cpuinfo"); err != nil {
		t.Fatalf("/proc/cpuinfo after reload: %v", err)
	}
	// System directories are persisted.
	if _, err := v2.ListDir("/home/user"); err != nil {
		t.Fatalf("ListDir after reload: %v", err)
	}
}

func TestCorruptImageRenamedAndReported(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "disk.img")
	if err := os.WriteFile(img, []byte("THIS IS NOT A VALID GOOS IMAGE"), 0o600); err != nil {
		t.Fatal(err)
	}

	v, err := NewVFSService(img)
	if err == nil {
		t.Fatal("corrupt image must return an error")
	}
	if !strings.Contains(err.Error(), "corrupt disk image") {
		t.Fatalf("error should mention corrupt image: %v", err)
	}
	// The original image is renamed to .corrupt instead of being overwritten.
	if _, statErr := os.Stat(img); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("corrupt image should be renamed away, stat err=%v", statErr)
	}
	if _, statErr := os.Stat(img + ".corrupt"); statErr != nil {
		t.Fatalf("backup .corrupt must exist: %v", statErr)
	}
	// The service continues in in-memory mode.
	if err := v.WriteFile("/tmp/keep.txt", []byte("data"), false); err != nil {
		t.Fatalf("VFS should still work after corrupt image: %v", err)
	}
	if b, err := v.ReadFile("/tmp/keep.txt"); err != nil || string(b) != "data" {
		t.Fatalf("read after corrupt load: %q err=%v", b, err)
	}
	// Recreating the service without an image starts with an empty filesystem and no error.
	v2, err := NewVFSService(img)
	if err != nil {
		t.Fatalf("second NewVFSService after rename should not error: %v", err)
	}
	if v2.LoadError() != nil {
		t.Fatalf("LoadError should be nil: %v", v2.LoadError())
	}
}

func TestTruncatedHeaderImage(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "disk.img")
	// Valid magic but a truncated body (count=5, no entries).
	if err := os.WriteFile(img, append([]byte("GOOSIMG1"), 5, 0, 0, 0), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := NewVFSService(img)
	if err == nil {
		t.Fatal("truncated image must return error")
	}
	if _, statErr := os.Stat(img + ".corrupt"); statErr != nil {
		t.Fatalf("truncated image should be backed up: %v", statErr)
	}
}

func TestValidImageNotRenamed(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "disk.img")
	v, err := NewVFSService(img)
	if err != nil {
		t.Fatalf("fresh: %v", err)
	}
	_ = v.WriteFile("/home/user/ok.txt", []byte("fine"), false)
	if err := v.SaveImage(); err != nil {
		t.Fatal(err)
	}
	if _, err := NewVFSService(img); err != nil {
		t.Fatalf("reload valid image: %v", err)
	}
	if _, err := os.Stat(img + ".corrupt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("valid image must NOT be renamed: %v", err)
	}
}

func TestSaveImageWithoutPath(t *testing.T) {
	v := NewEmpty()
	if err := v.SaveImage(); err == nil {
		t.Fatal("SaveImage without imgPath should error")
	}
}

func TestInitSamplePrograms(t *testing.T) {
	v := NewEmpty()
	v.InitSamplePrograms("MOV R0, 1\nHLT\n", []byte{1, 2, 3})
	b, err := v.ReadFile("/home/user/demo.asm")
	if err != nil || string(b) != "MOV R0, 1\nHLT\n" {
		t.Fatalf("demo.asm: %q err=%v", b, err)
	}
	b, err = v.ReadFile("/bin/sum10.bin")
	if err != nil || len(b) != 3 {
		t.Fatalf("sum10.bin: %v err=%v", b, err)
	}
}

func TestInitSampleProgramsPreservesUserFiles(t *testing.T) {
	v := NewEmpty()
	v.InitSamplePrograms("original source", []byte{1, 2, 3})
	if err := v.WriteFile("/home/user/demo.asm", []byte("user edit"), false); err != nil {
		t.Fatalf("edit demo.asm: %v", err)
	}
	// Rebooting must not overwrite user content; missing seed files are recreated.
	v.InitSamplePrograms("original source", []byte{1, 2, 3})
	b, err := v.ReadFile("/home/user/demo.asm")
	if err != nil || string(b) != "user edit" {
		t.Fatalf("demo.asm should keep user edit, got %q err=%v", b, err)
	}
	b, err = v.ReadFile("/bin/sum10.bin")
	if err != nil || len(b) != 3 {
		t.Fatalf("sum10.bin should remain, got %d bytes err=%v", len(b), err)
	}
	if err := v.Remove("/bin/sum10.bin"); err != nil {
		t.Fatalf("remove sum10.bin: %v", err)
	}
	v.InitSamplePrograms("new source", []byte{9})
	b, err = v.ReadFile("/bin/sum10.bin")
	if err != nil || len(b) != 1 || b[0] != 9 {
		t.Fatalf("missing sum10.bin should be recreated, got %v err=%v", b, err)
	}
	b, err = v.ReadFile("/home/user/demo.asm")
	if err != nil || string(b) != "user edit" {
		t.Fatalf("demo.asm must still keep user edit, got %q err=%v", b, err)
	}
}

func TestSaveImageAtomicReplacesAndLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "disk.img")
	v, err := NewVFSService(img)
	if err != nil {
		t.Fatalf("NewVFSService: %v", err)
	}
	if err := v.WriteFile("/home/user/a.txt", []byte("one"), false); err != nil {
		t.Fatal(err)
	}
	if err := v.SaveImage(); err != nil {
		t.Fatalf("first SaveImage: %v", err)
	}
	if err := v.WriteFile("/home/user/a.txt", []byte("two"), false); err != nil {
		t.Fatal(err)
	}
	if err := v.SaveImage(); err != nil {
		t.Fatalf("second SaveImage: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "disk.img" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("SaveImage left stray files: %v", names)
	}
	v2, err := NewVFSService(img)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	b, err := v2.ReadFile("/home/user/a.txt")
	if err != nil || string(b) != "two" {
		t.Fatalf("reload want 'two', got %q err=%v", b, err)
	}
}
