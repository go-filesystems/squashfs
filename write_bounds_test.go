// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package squashfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Reference: squashfs_fs.h (struct squashfs_lreg_inode_header, 9;
// squashfs_ldir_inode_header, 8) and mksquashfs.c create_inode(), which picks
// LREG when byte_size or start_block reaches 2^32.

// zeroTail is a synthetic file of size bytes: zeros, except the last len(tail)
// bytes. Nothing is allocated for the zeros.
type zeroTail struct {
	size int64
	tail []byte
}

func (z zeroTail) ReadAt(p []byte, off int64) (int, error) {
	for i := range p {
		p[i] = 0
		if pos := off + int64(i); pos >= z.size {
			return i, errors.New("read past end")
		} else if t := pos - (z.size - int64(len(z.tail))); t >= 0 {
			p[i] = z.tail[t]
		}
	}
	return len(p), nil
}

func TestEncodeFileInodeExtendedAboveFourGiB(t *testing.T) {
	le := binary.LittleEndian
	n := &node{mode: sIFREG | 0o644, mtime: 7, inodeNum: 9}
	const size = 5<<30 + 123
	const start = 6<<30 + 5
	body := encodeFileInode(n, size, start, 3, 77, []uint32{1, 2})
	if got := le.Uint16(body[0:]); got != inodeExtFile {
		t.Fatalf("type = %d, want LREG %d", got, inodeExtFile)
	}
	if got := le.Uint64(body[16:]); got != start {
		t.Errorf("start_block = %d, want %d", got, uint64(start))
	}
	if got := le.Uint64(body[24:]); got != size {
		t.Errorf("file_size = %d, want %d", got, uint64(size))
	}
	if got := le.Uint32(body[52:]); got != noXattr {
		t.Errorf("xattr = %#x, want none", got)
	}
	if le.Uint32(body[44:]) != 3 || le.Uint32(body[48:]) != 77 {
		t.Errorf("fragment fields wrong")
	}
	if len(body) != 56+8 || le.Uint32(body[56:]) != 1 || le.Uint32(body[60:]) != 2 {
		t.Errorf("block list wrong, len %d", len(body))
	}
}

func TestEncodeFileInodeBasicBelowFourGiB(t *testing.T) {
	le := binary.LittleEndian
	n := &node{mode: sIFREG | 0o644}
	body := encodeFileInode(n, math.MaxUint32, math.MaxUint32, invalidFrag, 0, nil)
	if got := le.Uint16(body[0:]); got != inodeBasicFile {
		t.Fatalf("type = %d, want basic file", got)
	}
	if le.Uint32(body[16:]) != math.MaxUint32 || le.Uint32(body[28:]) != math.MaxUint32 {
		t.Errorf("basic fields wrong")
	}
	// A start block of exactly 2^32 needs LREG even for a tiny file.
	body = encodeFileInode(n, 1, 1<<32, invalidFrag, 0, nil)
	if le.Uint16(body[0:]) != inodeExtFile || le.Uint64(body[16:]) != 1<<32 {
		t.Errorf("start_block 2^32 not encoded as LREG")
	}
}

// A file whose logical size passes 4 GiB round-trips through the writer and the
// reader. The content is synthetic zeros (a few MB once compressed).
func TestBuildFileLargerThanFourGiB(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 4 GiB logical file")
	}
	const size = int64(1)<<32 + 70000
	tail := []byte("end-of-a-big-file")
	root := &node{mode: sIFDIR | 0o755, children: []*node{
		{name: "big", mode: sIFREG | 0o644, src: zeroTail{size, tail}, size: size},
		{name: "after.txt", mode: sIFREG | 0o644, data: []byte("after")},
	}}
	img, err := buildImage(root, BuildOptions{Compressor: CompressZSTD})
	if err != nil {
		t.Fatalf("buildImage: %v", err)
	}
	fs, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	st, err := fs.Stat("/big")
	if err != nil {
		t.Fatal(err)
	}
	if uint64(st.Size()) != uint64(size) {
		t.Fatalf("Size = %d, want %d", st.Size(), size)
	}
	f, err := fs.OpenFile("/big")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(tail))
	if _, err := f.ReadAt(got, size-int64(len(tail))); err != nil && err.Error() != "EOF" {
		t.Fatalf("ReadAt tail: %v", err)
	}
	if !bytes.Equal(got, tail) {
		t.Errorf("tail = %q, want %q", got, tail)
	}
	mid := make([]byte, 16)
	if _, err := f.ReadAt(mid, 1<<32-8); err != nil {
		t.Fatalf("ReadAt across 4 GiB: %v", err)
	}
	if !bytes.Equal(mid, make([]byte, 16)) {
		t.Errorf("zeros across the 4 GiB mark read back non-zero")
	}
	if b, err := fs.ReadFile("/after.txt"); err != nil || string(b) != "after" {
		t.Errorf("file after the big one: %q, %v", b, err)
	}
}

// A directory listing above 64 KiB needs the extended directory inode.
func TestBuildLargeDirectoryUsesLDIR(t *testing.T) {
	const count = 4000
	root := &node{mode: sIFDIR | 0o755}
	for i := range count {
		root.children = append(root.children, &node{
			name: fmt.Sprintf("entry-with-a-longish-name-%06d", i),
			mode: sIFREG | 0o644, data: []byte{byte(i)},
		})
	}
	img, err := buildImage(root, BuildOptions{})
	if err != nil {
		t.Fatalf("buildImage: %v", err)
	}
	fs, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	in, err := readInode(fs, fs.sb.RootInode)
	if err != nil {
		t.Fatal(err)
	}
	if in.Type != inodeExtDir {
		t.Fatalf("root inode type = %d, want LDIR %d", in.Type, inodeExtDir)
	}
	ents, err := fs.ListDir("/")
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != count {
		t.Fatalf("ListDir = %d entries, want %d", len(ents), count)
	}
	if b, err := fs.ReadFile(fmt.Sprintf("/entry-with-a-longish-name-%06d", 3999)); err != nil || len(b) != 1 || b[0] != byte(3999%256) {
		t.Errorf("last entry: %v, %v", b, err)
	}
}

// Names the entry format cannot hold are refused, never wrapped.
func TestBuildRefusesBadNames(t *testing.T) {
	for name, nm := range map[string]string{
		"empty":    "",
		"slash":    "a/b",
		"too-long": strings.Repeat("x", squashNameLen+1),
	} {
		root := &node{mode: sIFDIR | 0o755, children: []*node{{name: nm, mode: sIFREG | 0o644}}}
		if _, err := buildImage(root, BuildOptions{}); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: err = %v, want ErrTooLarge", name, err)
		}
	}
	// The longest legal name still works.
	ok := strings.Repeat("y", squashNameLen)
	root := &node{mode: sIFDIR | 0o755, children: []*node{{name: ok, mode: sIFREG | 0o644, data: []byte("z")}}}
	img, err := buildImage(root, BuildOptions{})
	if err != nil {
		t.Fatalf("256-byte name: %v", err)
	}
	fs, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := fs.ReadFile("/" + ok); err != nil || string(b) != "z" {
		t.Errorf("256-byte name read back: %q, %v", b, err)
	}
}

// Parent inode and nlink of directories come from the tree, not constants.
func TestBuildDirectoryParentAndNlink(t *testing.T) {
	leaf := &node{name: "leaf", mode: sIFDIR | 0o755}
	mid := &node{name: "mid", mode: sIFDIR | 0o755, children: []*node{
		leaf,
		{name: "f", mode: sIFREG | 0o644, data: []byte("f")},
	}}
	other := &node{name: "other", mode: sIFDIR | 0o755}
	root := &node{mode: sIFDIR | 0o755, children: []*node{mid, other}}
	img, err := buildImage(root, BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	dirFields := func(n *node) (nlink, parent uint32) {
		blockOff, off := inodeRef(n.inodeRef)
		c, err := newMetaCursor(fs, int64(fs.sb.InodeTableStart)+blockOff, off)
		if err != nil {
			t.Fatal(err)
		}
		b, err := c.readN(32)
		if err != nil {
			t.Fatal(err)
		}
		if binary.LittleEndian.Uint16(b[0:]) != inodeBasicDir {
			t.Fatalf("not a basic dir")
		}
		return binary.LittleEndian.Uint32(b[20:]), binary.LittleEndian.Uint32(b[28:])
	}
	for _, c := range []struct {
		n      *node
		nlink  uint32
		parent uint32
	}{
		{root, 4, root.inodeNum}, // two subdirs + 2; the root is its own parent
		{mid, 3, root.inodeNum},
		{leaf, 2, mid.inodeNum},
		{other, 2, root.inodeNum},
	} {
		nl, p := dirFields(c.n)
		if nl != c.nlink || p != c.parent {
			t.Errorf("%q: nlink=%d parent=%d, want nlink=%d parent=%d", c.n.name, nl, p, c.nlink, c.parent)
		}
	}
	if root.inodeNum != 5 {
		t.Errorf("root inode number = %d, want the highest (5)", root.inodeNum)
	}
}

// Setuid, setgid and sticky survive BuildFromDir.
func TestBuildFromDirKeepsSpecialBits(t *testing.T) {
	dir := t.TempDir()
	for name, m := range map[string]os.FileMode{
		"suid":   0o755 | os.ModeSetuid,
		"sgid":   0o755 | os.ModeSetgid,
		"sticky": 0o777 | os.ModeSticky,
	} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, m); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "img.sqfs")
	if err := BuildFromDir(out, dir, BuildOptions{}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	fs, err := Open(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]uint32{"suid": 0o4755, "sgid": 0o2755, "sticky": 0o1777} {
		st, err := fs.Stat("/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if got := uint32(st.Mode()) & 0o7777; got != want {
			t.Errorf("%s: mode %#o, want %#o", name, got, want)
		}
	}
}

// Many subdirectories between two files push the inode-number delta past int16:
// the listing must split into several headers and still read back.
func TestBuildDirectoryDeltaSplitsHeaders(t *testing.T) {
	root := &node{mode: sIFDIR | 0o755}
	root.children = append(root.children, &node{name: "a", mode: sIFREG | 0o644, data: []byte("a")})
	big := &node{name: "b", mode: sIFDIR | 0o755}
	for i := range 40000 {
		big.children = append(big.children, &node{name: fmt.Sprintf("%05d", i), mode: sIFREG | 0o644})
	}
	root.children = append(root.children, big, &node{name: "c", mode: sIFREG | 0o644, data: []byte("c")})
	img, err := buildImage(root, BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/a", "/c"} {
		if b, err := fs.ReadFile(p); err != nil || len(b) != 1 {
			t.Errorf("%s: %q, %v", p, b, err)
		}
	}
	if ents, err := fs.ListDir("/b"); err != nil || len(ents) != 40000 {
		t.Errorf("ListDir /b: %d, %v", len(ents), err)
	}
}

type failReader struct{}

func (failReader) ReadAt([]byte, int64) (int, error) { return 0, errors.New("boom") }

// A source read error stops the build, for a full block and for a fragment tail.
func TestBuildPropagatesSourceReadError(t *testing.T) {
	for name, size := range map[string]int64{"block": 2 * defaultBlockSize, "tail": 100} {
		root := &node{mode: sIFDIR | 0o755, children: []*node{
			{name: "f", mode: sIFREG | 0o644, src: failReader{}, size: size},
		}}
		if _, err := buildImage(root, BuildOptions{}); err == nil || !strings.Contains(err.Error(), "boom") {
			t.Errorf("%s: err = %v, want the source error", name, err)
		}
	}
}

// A lazily supplied file reads back exactly, including through a reader that
// reports io.EOF together with the last bytes; a negative size is empty.
func TestBuildLazySourceRoundTrip(t *testing.T) {
	content := pattern(2*defaultBlockSize + 321)
	root := &node{mode: sIFDIR | 0o755, children: []*node{
		{name: "lazy", mode: sIFREG | 0o644, src: bytes.NewReader(content), size: int64(len(content))},
		{name: "neg", mode: sIFREG | 0o644, src: bytes.NewReader(content), size: -5},
	}}
	img, err := buildImage(root, BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := fs.ReadFile("/lazy"); err != nil || !bytes.Equal(b, content) {
		t.Errorf("lazy file differs (%v)", err)
	}
	if b, err := fs.ReadFile("/neg"); err != nil || len(b) != 0 {
		t.Errorf("negative size: %d bytes, %v; want empty", len(b), err)
	}
}

func TestBuildRefusesImageOverInMemoryLimit(t *testing.T) {
	old := maxImageBytes
	maxImageBytes = 1000
	t.Cleanup(func() { maxImageBytes = old })
	root := &node{mode: sIFDIR | 0o755, children: []*node{
		{name: "f", mode: sIFREG | 0o644, data: pattern(3 * defaultBlockSize)},
	}}
	if _, err := buildImage(root, BuildOptions{Uncompressed: true}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
}

func TestBuildRefusesDirectoryOverSizeLimit(t *testing.T) {
	old := maxDirFileSize
	maxDirFileSize = 100
	t.Cleanup(func() { maxDirFileSize = old })
	root := &node{mode: sIFDIR | 0o755}
	for i := range 20 {
		root.children = append(root.children, &node{name: fmt.Sprintf("file-%02d", i), mode: sIFREG | 0o644})
	}
	if _, err := buildImage(root, BuildOptions{}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
}

func TestNumberTreeRefusesInodeCountOverflow(t *testing.T) {
	iw := &imageWriter{inodeNum: math.MaxUint32}
	if err := iw.numberTree(&node{mode: sIFREG}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
	iw = &imageWriter{inodeNum: math.MaxUint32 - 1}
	if err := iw.numberTree(&node{mode: sIFREG}); err != nil || iw.inodeNum != math.MaxUint32 {
		t.Errorf("last legal inode: %v, number %d", err, iw.inodeNum)
	}
}

// A bad name two levels down is found by the recursion.
func TestNumberTreeRefusesNestedBadName(t *testing.T) {
	root := &node{mode: sIFDIR | 0o755, children: []*node{
		{name: "d", mode: sIFDIR | 0o755, children: []*node{{name: "a/b", mode: sIFREG}}},
	}}
	if err := (&imageWriter{}).numberTree(root); !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
}

// Table offsets that do not fit 32 bits are refused, not truncated.
func TestEmitDirInodeRefusesOffsetsOverFourGiB(t *testing.T) {
	newIW := func() *imageWriter {
		iw := &imageWriter{blockSize: defaultBlockSize}
		iw.inodes = &metaWriter{iw: iw}
		iw.dirs = &metaWriter{iw: iw}
		return iw
	}
	dir := &node{name: "d", mode: sIFDIR | 0o755}
	// dir-table start block past 2^32
	if err := newIW().emitDirInodeAt(dir, uint64(1)<<(32+16)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("dir start: err = %v, want ErrTooLarge", err)
	}
	if err := newIW().emitDirInodeAt(dir, uint64(1)<<(32+16)-1); err != nil {
		t.Errorf("dir start just below 2^32: %v", err)
	}
	// a child whose inode sits past 2^32 in the inode table
	dir.children = []*node{{name: "c", mode: sIFREG, inodeNum: 1, inodeRef: uint64(1) << (32 + 16)}}
	if err := newIW().emitDirInode(dir); !errors.Is(err, ErrTooLarge) {
		t.Errorf("child ref: err = %v, want ErrTooLarge", err)
	}
	dir.children[0].inodeRef = uint64(1)<<(32+16) - 1
	if err := newIW().emitDirInode(dir); err != nil {
		t.Errorf("child ref just below 2^32: %v", err)
	}
}
