// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package squashfs

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// defaultBlockSize is the data block size used by Build (matches mksquashfs).
const defaultBlockSize = 131072

// Superblock flag bits relevant to the writer.
const (
	flagUncompressedInodes = 0x0001
	flagUncompressedData   = 0x0002
	flagNoFragments        = 0x0010
	flagNoXattrs           = 0x0200
	flagCompressorOptions  = 0x0400 // a compressor-options block follows the superblock
)

// LZ4 compressor-options values. SquashFS 4.0 requires an options block after
// the superblock when the LZ4 compressor is used (unlike gzip/zstd/xz, whose
// options are optional): struct { __le32 version; __le32 flags; }. version is
// always LZ4_LEGACY and we encode high-compression blocks, so flags = LZ4_HC.
const (
	lz4OptionsVersion = 1 // LZ4_LEGACY
	lz4OptionsFlagHC  = 1 // LZ4_HC
)

// BuildOptions configures image creation.
type BuildOptions struct {
	// Uncompressed stores metadata and data blocks without compression.
	// When set it overrides Compressor.
	Uncompressed bool

	// Compressor selects the block compressor. The zero value is gzip
	// (zlib), matching mksquashfs's default. Ignored when Uncompressed is set.
	Compressor Compressor

	// NoFragments disables fragment packing, reverting to the legacy behaviour
	// where every regular file is stored as full data blocks. When false
	// (default) the tails of files smaller than one block, and whole sub-block
	// files, are packed into shared fragment blocks to shrink the image.
	NoFragments bool
}

// node is an in-memory tree element used while building an image.
type node struct {
	name     string
	mode     uint16 // full mode (type bits + perms)
	uid, gid uint32
	target   string // symlink target
	data     []byte // regular-file contents
	// src, when data is nil, supplies the contents lazily: size bytes read
	// through ReadAt. It lets a test (or a later streaming scan) describe a
	// file larger than 4 GiB without allocating it.
	src      io.ReaderAt
	size     int64
	mtime    uint32  // modification time, unix seconds (clamped to uint32)
	children []*node // directory entries
	// filled in during emit:
	inodeRef  uint64
	inodeNum  uint32
	parentNum uint32 // inode number of the containing directory (root: itself)
}

// length is the size in bytes of the regular file's contents.
func (n *node) length() uint64 {
	if n.data == nil && n.src != nil {
		return uint64(max(n.size, 0))
	}
	return uint64(len(n.data))
}

// readAt fills p with the contents starting at off.
func (n *node) readAt(p []byte, off uint64) error {
	if n.data == nil && n.src != nil {
		_, err := n.src.ReadAt(p, int64(off))
		if err == io.EOF && off+uint64(len(p)) <= n.length() {
			err = nil
		}
		return err
	}
	copy(p, n.data[off:])
	return nil
}

// unrepresentable wraps ErrTooLarge for a value the on-disk format cannot hold.
func unrepresentable(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrTooLarge, fmt.Sprintf(format, args...))
}

// BuildFromDir creates a SquashFS image at imgPath from the directory tree
// rooted at srcDir. It is the write-side counterpart of the reader: the result
// is a standard SquashFS 4.0 image that unsquashfs (and this package) can read.
func BuildFromDir(imgPath, srcDir string, opts BuildOptions) error {
	root, err := scanDir(srcDir)
	if err != nil {
		return err
	}
	img, err := buildImage(root, opts)
	if err != nil {
		return err
	}
	return os.WriteFile(imgPath, img, 0o644)
}

// scanDir builds a node tree from a host directory.
func scanDir(dir string) (*node, error) {
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	root := &node{name: "", mode: sIFDIR | permBits(fi.Mode()), mtime: unixSeconds(fi)}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		child, err := scanEntry(filepath.Join(dir, e.Name()), e.Name())
		if err != nil {
			return nil, err
		}
		if child != nil {
			root.children = append(root.children, child)
		}
	}
	return root, nil
}

func scanEntry(path, name string) (*node, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	switch {
	case fi.IsDir():
		n := &node{name: name, mode: sIFDIR | permBits(fi.Mode()), mtime: unixSeconds(fi)}
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			c, err := scanEntry(filepath.Join(path, e.Name()), e.Name())
			if err != nil {
				return nil, err
			}
			if c != nil {
				n.children = append(n.children, c)
			}
		}
		return n, nil
	case fi.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(path)
		if err != nil {
			return nil, err
		}
		return &node{name: name, mode: sIFLNK | 0o777, target: target, mtime: unixSeconds(fi)}, nil
	case fi.Mode().IsRegular():
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		return &node{name: name, mode: sIFREG | permBits(fi.Mode()), data: data, mtime: unixSeconds(fi)}, nil
	default:
		return nil, nil // skip devices/fifos/sockets for now
	}
}

// permBits is the 12 permission bits of m: rwx for owner, group and other plus
// the setuid, setgid and sticky bits, which Mode.Perm() alone drops.
func permBits(m os.FileMode) uint16 {
	b := uint16(m.Perm())
	if m&os.ModeSetuid != 0 {
		b |= 0o4000
	}
	if m&os.ModeSetgid != 0 {
		b |= 0o2000
	}
	if m&os.ModeSticky != 0 {
		b |= 0o1000
	}
	return b
}

// imageWriter accumulates the on-disk image as it is built.
type imageWriter struct {
	opts      BuildOptions
	comp      compressor   // block encoder (nil when Uncompressed)
	data      bytes.Buffer // whole image; starts with the 96-byte superblock placeholder
	inodes    *metaWriter
	dirs      *metaWriter
	inodeNum  uint32
	blockSize uint32
	modTime   uint32 // superblock mod_time

	// Fragment packing state (used unless opts.NoFragments).
	fragBuf     []byte          // pending uncompressed fragment block payload
	fragEntries []fragmentEntry // emitted fragment blocks (one per table entry)
}

// metaWriter buffers metadata and emits 8 KiB blocks (each: 2-byte header +
// payload). It tracks enough state to hand out inode/dir references.
type metaWriter struct {
	iw  *imageWriter
	out bytes.Buffer // emitted metadata blocks (header + payload)
	buf []byte       // pending uncompressed payload (< metaBlockMax)
}

// ref returns the reference (blockStart<<16 | inBlockOffset) of the next byte.
func (m *metaWriter) ref() uint64 {
	return uint64(m.out.Len())<<16 | uint64(len(m.buf))
}

func (m *metaWriter) write(p []byte) {
	m.buf = append(m.buf, p...)
	for len(m.buf) >= metaBlockMax {
		m.emit(m.buf[:metaBlockMax])
		m.buf = append([]byte(nil), m.buf[metaBlockMax:]...)
	}
}

func (m *metaWriter) finish() {
	if len(m.buf) > 0 {
		m.emit(m.buf)
		m.buf = nil
	}
}

// emit writes one metadata block (2-byte header + payload) to m.out.
func (m *metaWriter) emit(payload []byte) {
	stored, compressed := m.iw.compress(payload, m.iw.opts.Uncompressed)
	hdr := uint16(len(stored))
	if !compressed {
		hdr |= metaHeaderCompressedBit
	}
	var h [2]byte
	binary.LittleEndian.PutUint16(h[:], hdr)
	m.out.Write(h[:])
	m.out.Write(stored)
}

// compress returns the stored bytes and whether they are compressed. It falls
// back to storing raw when compression fails or does not shrink the block
// (matching mksquashfs / what the reader expects).
func (iw *imageWriter) compress(payload []byte, forceRaw bool) (stored []byte, compressed bool) {
	if forceRaw || iw.comp == nil || len(payload) == 0 {
		return payload, false
	}
	out, err := iw.comp.compress(payload)
	if err != nil || len(out) >= len(payload) {
		return payload, false // no gain (or incompressible) — store raw
	}
	return out, true
}

// buildImage lays out and returns a complete SquashFS image for the tree.
func buildImage(root *node, opts BuildOptions) ([]byte, error) {
	iw := &imageWriter{opts: opts, blockSize: defaultBlockSize, modTime: newestMTime(root)}
	if !opts.Uncompressed {
		c, err := newCompressor(opts.Compressor)
		if err != nil {
			return nil, err
		}
		iw.comp = c
	}
	iw.inodes = &metaWriter{iw: iw}
	iw.dirs = &metaWriter{iw: iw}

	// Superblock placeholder. For LZ4 a mandatory compressor-options block must
	// immediately follow the superblock (real unsquashfs rejects the image
	// otherwise); everything after is addressed by absolute offset, so emitting
	// it here keeps the rest of the layout correct automatically.
	iw.data.Write(make([]byte, superblockSize))
	iw.writeCompressorOptions()

	// Number every inode up front (post-order, children sorted by name) so a
	// directory knows its parent's number and its subdirectory count when it is
	// emitted, instead of the old hard-coded parent of 1.
	if err := iw.numberTree(root); err != nil {
		return nil, err
	}
	setParents(root, root.inodeNum)

	// Emit the tree (post-order: children before their parent directory).
	if err := iw.emitNode(root); err != nil {
		return nil, err
	}
	// Flush any remaining packed fragment data before the metadata tables.
	iw.flushFragment()
	rootRef := root.inodeRef
	inodeCount := iw.inodeNum

	iw.inodes.finish()
	iw.dirs.finish()

	inodeTableStart := uint64(iw.data.Len())
	iw.data.Write(iw.inodes.out.Bytes())
	dirTableStart := uint64(iw.data.Len())
	iw.data.Write(iw.dirs.out.Bytes())

	// Fragment table: one or more metadata blocks of 16-byte entries, then a
	// flat array of u64 metadata-block offsets. Absent when no fragments.
	fragTableStart := bytesUsedNoTable
	if len(iw.fragEntries) > 0 {
		fragTableStart = iw.writeFragmentTable()
	}

	// ID table: one metadata block holding the single id value (0), then a
	// u64 index pointing at that block.
	idValuesAt := uint64(iw.data.Len())
	var idBlock [4]byte // one id = 0
	iw.writeMetaBlock(idBlock[:])
	idTableStart := uint64(iw.data.Len())
	var idPtr [8]byte
	binary.LittleEndian.PutUint64(idPtr[:], idValuesAt)
	iw.data.Write(idPtr[:])

	bytesUsed := uint64(iw.data.Len())

	// Patch the superblock.
	sb := iw.superblock(rootRef, inodeCount, inodeTableStart, dirTableStart,
		idTableStart, fragTableStart, uint32(len(iw.fragEntries)), bytesUsed)
	out := iw.data.Bytes()
	copy(out[:superblockSize], sb)
	// mksquashfs pads the image to 4096 bytes, and so must we: a loop device or
	// a block device is a whole number of sectors, and the kernel refuses (with
	// no message) an image whose bytes_used lies beyond the device's end (#42).
	// bytes_used itself stays the unpadded end, as mksquashfs leaves it.
	if rem := len(out) % imagePad; rem != 0 {
		out = append(out, make([]byte, imagePad-rem)...)
	}
	return out, nil
}

// imagePad is the alignment of the finished image (mksquashfs: 4096).
const imagePad = 4096

// unixSeconds is fi's modification time as unix seconds, clamped to the range
// of the 32-bit field.
func unixSeconds(fi os.FileInfo) uint32 {
	s := fi.ModTime().Unix()
	if s < 0 {
		return 0
	}
	if s > int64(^uint32(0)) {
		return ^uint32(0)
	}
	return uint32(s)
}

// newestMTime is the largest mtime in the tree.
func newestMTime(n *node) uint32 {
	m := n.mtime
	for _, c := range n.children {
		if v := newestMTime(c); v > m {
			m = v
		}
	}
	return m
}

// bytesUsedNoTable is the FragTableStart value written when there are no
// fragments; mksquashfs points it just past the data, the reader ignores it
// when FragCount is 0.
const bytesUsedNoTable = ^uint64(0)

// writeFragmentTable writes the fragment entries (16-byte records packed into
// metadata blocks) followed by a u64 index of block offsets, and returns the
// index start (the FragTableStart superblock field).
func (iw *imageWriter) writeFragmentTable() uint64 {
	le := binary.LittleEndian
	var blockOffsets []uint64
	for i := 0; i < len(iw.fragEntries); i += fragPerMetaBlock {
		end := i + fragPerMetaBlock
		if end > len(iw.fragEntries) {
			end = len(iw.fragEntries)
		}
		blockOffsets = append(blockOffsets, uint64(iw.data.Len()))
		payload := make([]byte, 0, (end-i)*fragEntrySize)
		for _, fe := range iw.fragEntries[i:end] {
			var rec [fragEntrySize]byte
			le.PutUint64(rec[0:], fe.start)
			le.PutUint32(rec[8:], fe.sizeWord)
			// rec[12:16] unused (0)
			payload = append(payload, rec[:]...)
		}
		iw.writeMetaBlock(payload)
	}
	start := uint64(iw.data.Len())
	for _, off := range blockOffsets {
		var b [8]byte
		le.PutUint64(b[:], off)
		iw.data.Write(b[:])
	}
	return start
}

// hasCompressorOptions reports whether the selected compressor requires an
// options block to follow the superblock. Only LZ4 does among those we write.
func (iw *imageWriter) hasCompressorOptions() bool {
	return iw.comp != nil && iw.comp.id() == compLZ4
}

// writeCompressorOptions emits the compressor-options metadata block when the
// compressor mandates one. The payload is stored uncompressed (the metadata
// header's raw bit is set), exactly as mksquashfs writes it.
func (iw *imageWriter) writeCompressorOptions() {
	if !iw.hasCompressorOptions() {
		return
	}
	le := binary.LittleEndian
	var payload [8]byte // struct { __le32 version; __le32 flags; }
	le.PutUint32(payload[0:], lz4OptionsVersion)
	le.PutUint32(payload[4:], lz4OptionsFlagHC)
	var h [2]byte
	le.PutUint16(h[:], uint16(len(payload))|metaHeaderCompressedBit) // raw, uncompressed
	iw.data.Write(h[:])
	iw.data.Write(payload[:])
}

// writeMetaBlock appends a single standalone metadata block to the image.
func (iw *imageWriter) writeMetaBlock(payload []byte) {
	stored, compressed := iw.compress(payload, iw.opts.Uncompressed)
	hdr := uint16(len(stored))
	if !compressed {
		hdr |= metaHeaderCompressedBit
	}
	var h [2]byte
	binary.LittleEndian.PutUint16(h[:], hdr)
	iw.data.Write(h[:])
	iw.data.Write(stored)
}

// emitNode writes data, directory entries and the inode for n (post-order),
// setting n.inodeRef / n.inodeNum.
func (iw *imageWriter) emitNode(n *node) error {
	switch {
	case n.mode&0xF000 == sIFDIR:
		for _, c := range n.children {
			if err := iw.emitNode(c); err != nil {
				return err
			}
		}
		return iw.emitDirInode(n)
	case n.mode&0xF000 == sIFLNK:
		iw.emitSymlinkInode(n)
		return nil
	default: // regular file
		return iw.emitFileInode(n)
	}
}

// numberTree gives every node its inode number, post-order (children before
// their directory, children sorted by name), and rejects what the directory
// entry format cannot hold. The count of numbers handed out ends in
// iw.inodeNum.
func (iw *imageWriter) numberTree(n *node) error {
	if n.mode&0xF000 == sIFDIR {
		sort.SliceStable(n.children, func(i, j int) bool { return n.children[i].name < n.children[j].name })
		for _, c := range n.children {
			// A directory entry stores len(name)-1 in 16 bits and the format
			// caps names at SQUASHFS_NAME_LEN (256); '/' and NUL cannot appear.
			if l := len(c.name); l == 0 || l > squashNameLen || strings.ContainsAny(c.name, "/\x00") {
				return unrepresentable("directory entry name %q (length %d) is not 1..%d bytes without '/' or NUL", c.name, l, squashNameLen)
			}
			if err := iw.numberTree(c); err != nil {
				return err
			}
		}
	}
	if iw.inodeNum == math.MaxUint32 {
		return unrepresentable("more than %d inodes", uint32(math.MaxUint32))
	}
	iw.inodeNum++
	n.inodeNum = iw.inodeNum
	return nil
}

// squashNameLen is SQUASHFS_NAME_LEN, the longest directory-entry name.
const squashNameLen = 256

// setParents records, for every node, the number of the directory holding it.
// The root's parent is the root itself, as mksquashfs writes it.
func setParents(n *node, parent uint32) {
	n.parentNum = parent
	for _, c := range n.children {
		setParents(c, n.inodeNum)
	}
}

// emitFileInode writes a file's data blocks then its file inode: a basic one,
// or an extended (LREG) one when the size or the start of the blocks does not
// fit in 32 bits. When fragment packing is enabled the trailing partial block
// (size mod blockSize) is appended to a shared fragment block instead of a
// full data block.
func (iw *imageWriter) emitFileInode(n *node) error {
	useFrag := !iw.opts.NoFragments
	bs := uint64(iw.blockSize)
	size := n.length()

	// Number of bytes stored as full data blocks. With fragments enabled this
	// is floor(size/blockSize)*blockSize, leaving the remainder for a fragment;
	// otherwise the whole file is full blocks (last one short).
	fullLen := size
	if useFrag {
		fullLen = (size / bs) * bs
	}

	blocksStart := uint64(iw.data.Len())
	var blockSizes []uint32
	buf := make([]byte, 0, bs)
	for off := uint64(0); off < fullLen; off += bs {
		end := min(off+bs, fullLen)
		// bytes.Buffer cannot hold more than MaxInt bytes (2 GiB on a 32-bit
		// build); say so instead of panicking.
		if uint64(iw.data.Len())+(end-off) > maxImageBytes {
			return unrepresentable("image larger than %d bytes cannot be built in memory on this platform", maxImageBytes)
		}
		buf = buf[:end-off]
		if err := n.readAt(buf, off); err != nil {
			return fmt.Errorf("squashfs: read %q at %d: %w", n.name, off, err)
		}
		blockSizes = append(blockSizes, iw.writeDataBlock(buf))
	}

	fragIdx := uint32(invalidFrag)
	fragOffset := uint32(0)
	if useFrag && fullLen < size {
		tail := make([]byte, size-fullLen)
		if err := n.readAt(tail, fullLen); err != nil {
			return fmt.Errorf("squashfs: read %q at %d: %w", n.name, fullLen, err)
		}
		fragIdx, fragOffset = iw.addToFragment(tail)
	}

	n.inodeRef = iw.inodes.ref()
	iw.inodes.write(encodeFileInode(n, size, blocksStart, fragIdx, fragOffset, blockSizes))
	return nil
}

// encodeFileInode returns the inode-table bytes of a regular file. Like
// mksquashfs (create_inode) it emits the extended LREG inode (type 9, 64-bit
// start_block and file_size) as soon as the size or the start of the data
// blocks reaches 2^32, and the basic inode (type 2) otherwise.
func encodeFileInode(n *node, size, blocksStart uint64, fragIdx, fragOffset uint32, blockSizes []uint32) []byte {
	le := binary.LittleEndian
	long := size > math.MaxUint32 || blocksStart > math.MaxUint32
	var body []byte
	if long {
		body = make([]byte, 16+40)
		le.PutUint16(body[0:], inodeExtFile)
	} else {
		body = make([]byte, 16+16)
		le.PutUint16(body[0:], inodeBasicFile)
	}
	le.PutUint16(body[2:], n.mode&0o7777)
	le.PutUint16(body[4:], 0) // uid idx
	le.PutUint16(body[6:], 0) // gid idx
	le.PutUint32(body[8:], n.mtime)
	le.PutUint32(body[12:], n.inodeNum)
	if long {
		le.PutUint64(body[16:], blocksStart)
		le.PutUint64(body[24:], size)
		le.PutUint64(body[32:], 0) // sparse: bytes of holes, none recorded
		le.PutUint32(body[40:], 1) // nlink
		le.PutUint32(body[44:], fragIdx)
		le.PutUint32(body[48:], fragOffset)
		le.PutUint32(body[52:], noXattr)
	} else {
		le.PutUint32(body[16:], uint32(blocksStart))
		le.PutUint32(body[20:], fragIdx)    // fragment table index
		le.PutUint32(body[24:], fragOffset) // offset within fragment block
		le.PutUint32(body[28:], uint32(size))
	}
	for _, s := range blockSizes {
		body = le.AppendUint32(body, s)
	}
	return body
}

// addToFragment appends tail to the current fragment block, flushing first if
// it would overflow blockSize, and returns the (fragmentIndex, offset) for the
// file inode. The fragment index is the entry the block will occupy once
// emitted: flushed blocks become entries in order, so the index equals the
// number of already-emitted entries plus (when the buffer is non-empty) one for
// the block now being accumulated.
func (iw *imageWriter) addToFragment(tail []byte) (idx, offset uint32) {
	if len(iw.fragBuf)+len(tail) > int(iw.blockSize) {
		iw.flushFragment()
	}
	offset = uint32(len(iw.fragBuf))
	idx = uint32(len(iw.fragEntries)) // entry index of the in-progress block
	iw.fragBuf = append(iw.fragBuf, tail...)
	return idx, offset
}

// flushFragment writes the pending fragment block (if any) as one data block
// and records its fragment-table entry.
func (iw *imageWriter) flushFragment() {
	if len(iw.fragBuf) == 0 {
		return
	}
	start := uint64(iw.data.Len())
	sz := iw.writeDataBlock(iw.fragBuf)
	iw.fragEntries = append(iw.fragEntries, fragmentEntry{start: start, sizeWord: sz})
	iw.fragBuf = iw.fragBuf[:0]
}

// writeDataBlock appends one (optionally compressed) data block and returns its
// size word (low 24 bits = on-disk length; bit 24 set = stored uncompressed).
func (iw *imageWriter) writeDataBlock(block []byte) uint32 {
	stored, compressed := iw.compress(block, iw.opts.Uncompressed)
	iw.data.Write(stored)
	sz := uint32(len(stored))
	if !compressed {
		sz |= dataUncompressedBit
	}
	return sz
}

func (iw *imageWriter) emitSymlinkInode(n *node) {
	n.inodeRef = iw.inodes.ref()
	le := binary.LittleEndian
	body := make([]byte, 16+8)
	le.PutUint16(body[0:], inodeBasicSymlink)
	le.PutUint16(body[2:], n.mode&0o7777)
	le.PutUint32(body[8:], n.mtime)
	le.PutUint32(body[12:], n.inodeNum)
	le.PutUint32(body[16:], 1) // nlink
	le.PutUint32(body[20:], uint32(len(n.target)))
	body = append(body, []byte(n.target)...)
	iw.inodes.write(body)
}

// emitDirInode writes n's directory listing into the dir table, then its
// basic-directory inode. Children must already be emitted.
func (iw *imageWriter) emitDirInode(n *node) error {
	return iw.emitDirInodeAt(n, iw.dirs.ref())
}

// Limits the writer enforces; variables so a test can lower them instead of
// allocating gigabytes.
var (
	// maxImageBytes bounds the in-memory image (a bytes.Buffer holds at most
	// MaxInt bytes: 2 GiB on a 32-bit build).
	maxImageBytes uint64 = math.MaxInt
	// maxDirFileSize is the largest directory file_size (u32), listing + 3.
	maxDirFileSize uint64 = math.MaxUint32
)

// emitDirInodeAt is emitDirInode for a directory listing that will start at
// the dir-table reference dirStart.
func (iw *imageWriter) emitDirInodeAt(n *node, dirStart uint64) error {
	if dirStart >= uint64(1)<<48 { // block part (dirStart>>16) beyond 32 bits
		return unrepresentable("directory table offset %d does not fit the 32-bit start_block", dirStart>>16)
	}
	dirBlock := uint32(dirStart >> 16)
	dirOffset := uint16(dirStart & 0xFFFF)

	listing, err := iw.buildDirListing(n)
	if err != nil {
		return err
	}
	// file_size counts the listing plus 3 (the implicit "." and ".." bias).
	fileSize := uint64(len(listing)) + 3
	if fileSize > maxDirFileSize {
		return unrepresentable("directory %q: listing of %d bytes exceeds 2^32-1", n.name, len(listing))
	}
	iw.dirs.write(listing)

	n.inodeRef = iw.inodes.ref()

	// nlink counts "." , the entry in the parent and one ".." per subdirectory.
	nlink := uint32(2)
	for _, c := range n.children {
		if c.mode&0xF000 == sIFDIR {
			nlink++
		}
	}

	le := binary.LittleEndian
	var body []byte
	if fileSize > math.MaxUint16 {
		// Basic directories hold a 16-bit size: use LDIR (type 8).
		body = make([]byte, 16+24)
		le.PutUint16(body[0:], inodeExtDir)
		le.PutUint32(body[16:], nlink)
		le.PutUint32(body[20:], uint32(fileSize))
		le.PutUint32(body[24:], dirBlock)
		le.PutUint32(body[28:], n.parentNum)
		le.PutUint16(body[32:], 0) // i_count: no directory index
		le.PutUint16(body[34:], dirOffset)
		le.PutUint32(body[36:], noXattr)
	} else {
		body = make([]byte, 16+16)
		le.PutUint16(body[0:], inodeBasicDir)
		le.PutUint32(body[16:], dirBlock)
		le.PutUint32(body[20:], nlink)
		le.PutUint16(body[24:], uint16(fileSize))
		le.PutUint16(body[26:], dirOffset)
		le.PutUint32(body[28:], n.parentNum)
	}
	le.PutUint16(body[2:], n.mode&0o7777)
	le.PutUint32(body[8:], n.mtime)
	le.PutUint32(body[12:], n.inodeNum)
	iw.inodes.write(body)
	return nil
}

// buildDirListing encodes n's children as SquashFS directory headers+entries.
// All children of one inode-table metadata block share a header (≤256 entries).
func (iw *imageWriter) buildDirListing(n *node) ([]byte, error) {
	le := binary.LittleEndian
	var out []byte
	i := 0
	for i < len(n.children) {
		// Group entries that share the same inode-table metadata block and fit
		// within 256 per header.
		if n.children[i].inodeRef >= uint64(1)<<48 {
			return nil, unrepresentable("inode table offset %d does not fit the 32-bit directory header start", n.children[i].inodeRef>>16)
		}
		baseBlock := uint32(n.children[i].inodeRef >> 16)
		baseInode := n.children[i].inodeNum
		j := i + 1 // the first entry always belongs to its own header
		// A new header also starts when the inode-number delta would not fit
		// the entry's signed 16 bits (post-order numbering can spread siblings).
		for j < len(n.children) && j-i < 256 && n.children[j].inodeRef>>16 == uint64(baseBlock) {
			if d := int64(n.children[j].inodeNum) - int64(baseInode); d < math.MinInt16 || d > math.MaxInt16 {
				break
			}
			j++
		}
		hdr := make([]byte, 12)
		le.PutUint32(hdr[0:], uint32(j-i-1)) // count - 1
		le.PutUint32(hdr[4:], baseBlock)     // start block
		le.PutUint32(hdr[8:], baseInode)     // base inode number
		out = append(out, hdr...)
		for _, c := range n.children[i:j] {
			// Names were validated by numberTree (1..256 bytes), and the delta
			// fits int16 by the grouping rule above.
			delta := int64(c.inodeNum) - int64(baseInode)
			e := make([]byte, 8)
			le.PutUint16(e[0:], uint16(c.inodeRef&0xFFFF)) // offset in inode block
			le.PutUint16(e[2:], uint16(int16(delta)))      // inode delta
			le.PutUint16(e[4:], dirEntryType(c.mode))      // type
			le.PutUint16(e[6:], uint16(len(c.name)-1))     // name length - 1
			e = append(e, []byte(c.name)...)
			out = append(out, e...)
		}
		i = j
	}
	return out, nil
}

// dirEntryType maps a mode to the SquashFS basic inode type stored in dir
// entries.
func dirEntryType(mode uint16) uint16 {
	switch mode & 0xF000 {
	case sIFDIR:
		return inodeBasicDir
	case sIFLNK:
		return inodeBasicSymlink
	default:
		return inodeBasicFile
	}
}

// superblock builds the 96-byte SquashFS 4.0 superblock.
func (iw *imageWriter) superblock(rootRef uint64, inodeCount uint32, inodeStart, dirStart, idStart, fragStart uint64, fragCount uint32, bytesUsed uint64) []byte {
	compID := uint16(compGZIP)
	if iw.comp != nil {
		compID = iw.comp.id()
	}
	le := binary.LittleEndian
	b := make([]byte, superblockSize)
	le.PutUint32(b[0x00:], Magic)
	le.PutUint32(b[0x04:], inodeCount)
	le.PutUint32(b[0x08:], iw.modTime) // mod_time: the newest inode
	le.PutUint32(b[0x0C:], iw.blockSize)
	le.PutUint32(b[0x10:], fragCount)
	le.PutUint16(b[0x14:], compID)
	le.PutUint16(b[0x16:], blockLog(iw.blockSize))
	flags := uint16(flagNoXattrs)
	if fragCount == 0 {
		flags |= flagNoFragments
	}
	if iw.opts.Uncompressed {
		flags |= flagUncompressedInodes | flagUncompressedData
	}
	if iw.hasCompressorOptions() {
		flags |= flagCompressorOptions
	}
	le.PutUint16(b[0x18:], flags)
	le.PutUint16(b[0x1A:], 1) // id count
	le.PutUint16(b[0x1C:], 4) // version major
	le.PutUint16(b[0x1E:], 0) // version minor
	le.PutUint64(b[0x20:], rootRef)
	le.PutUint64(b[0x28:], bytesUsed)
	le.PutUint64(b[0x30:], idStart)
	le.PutUint64(b[0x38:], 0xFFFFFFFFFFFFFFFF) // xattr table: none
	le.PutUint64(b[0x40:], inodeStart)
	le.PutUint64(b[0x48:], dirStart)
	le.PutUint64(b[0x50:], fragStart)          // fragment table (or sentinel when none)
	le.PutUint64(b[0x58:], 0xFFFFFFFFFFFFFFFF) // lookup/export table: none
	return b
}

func blockLog(bs uint32) uint16 {
	l := uint16(0)
	for v := bs; v > 1; v >>= 1 {
		l++
	}
	return l
}
