// Package gitindex tells whether two versions of .git/index stage the same
// files. Git also keeps file times and other caches in there, and rewrites them
// during commands that change nothing, such as "git status".
package gitindex

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"path"
	"strings"
)

// Limit is the largest index that is read. It is enough for millions of files.
const Limit = 512 << 20

// Is reports whether rel is where Git keeps an index, including those of
// worktrees and submodules.
func Is(rel string) bool {
	return path.Base(rel) == "index" && strings.Contains("/"+rel, "/.git/")
}

// Digest returns a hash of what an index stages, without the caches. It is
// empty when the index is damaged or uses something unknown. Then only the
// exact content counts.
func Digest(r io.Reader) string {
	b, err := io.ReadAll(io.LimitReader(r, Limit+1))
	if err != nil || len(b) > Limit || len(b) < 12+sha256.Size || string(b[:4]) != "DIRC" {
		return ""
	}
	// The file does not say which hash the repository uses, but it ends with
	// a checksum. Git leaves that at zero when index.skipHash is set.
	oid := 0
	end := len(b) - sha1.Size
	if sum := sha1.Sum(b[:end]); bytes.Equal(sum[:], b[end:]) {
		oid = sha1.Size
	} else if sum := sha256.Sum256(b[:len(b)-sha256.Size]); bytes.Equal(sum[:], b[len(b)-sha256.Size:]) {
		oid, end = sha256.Size, len(b)-sha256.Size
	} else if zero(b[end:]) && !zero(b[len(b)-sha256.Size:]) {
		oid = sha1.Size
	} else {
		return ""
	}
	return digest(b[:end], oid)
}

func zero(b []byte) bool { return len(bytes.Trim(b, "\x00")) == 0 }

func digest(b []byte, oid int) string {
	version, count := binary.BigEndian.Uint32(b[4:]), binary.BigEndian.Uint32(b[8:])
	if version < 2 || version > 4 {
		return ""
	}
	const (
		modeAt = 24 // after the two times, the device and the inode
		oidAt  = 40 // after the owner and the size

		extended = 0x4000
		keep     = 0xB000 // "assume unchanged" and the merge stage
	)
	h := sha256.New()
	var name []byte
	pos := 12
	for ; count > 0; count-- {
		start := pos
		if len(b)-pos < oidAt+oid+2 {
			return ""
		}
		mode, id := b[pos+modeAt:pos+modeAt+4], b[pos+oidAt:pos+oidAt+oid]
		pos += oidAt + oid
		flags := binary.BigEndian.Uint16(b[pos:])
		pos += 2
		var more uint16
		if flags&extended != 0 {
			if version < 3 || len(b)-pos < 2 {
				return ""
			}
			more = binary.BigEndian.Uint16(b[pos:])
			pos += 2
		}
		if version == 4 {
			// The name continues the previous one after dropping some bytes.
			drop, n := varint(b[pos:])
			if n == 0 || drop > len(name) {
				return ""
			}
			pos += n
			name = name[:len(name)-drop]
		} else {
			name = name[:0]
		}
		n := bytes.IndexByte(b[pos:], 0)
		if n < 0 {
			return ""
		}
		name = append(name, b[pos:pos+n]...)
		pos += n + 1
		if version < 4 {
			pos = start + (pos-start+7)/8*8
			if pos > len(b) {
				return ""
			}
		}
		var fixed [8]byte
		binary.BigEndian.PutUint16(fixed[0:], flags&keep)
		binary.BigEndian.PutUint16(fixed[2:], more)
		binary.BigEndian.PutUint32(fixed[4:], uint32(len(name)))
		h.Write(fixed[:])
		h.Write(mode)
		h.Write(id)
		h.Write(name)
	}
	for pos < len(b) {
		if len(b)-pos < 8 {
			return ""
		}
		kind, size := string(b[pos:pos+4]), int64(binary.BigEndian.Uint32(b[pos+4:]))
		if size > int64(len(b)-pos-8) {
			return ""
		}
		data := b[pos : pos+8+int(size)]
		pos += len(data)
		switch kind {
		case "TREE", "UNTR", "FSMN", "EOIE", "IEOT":
			// Caches that Git can rebuild.
		case "REUC":
			h.Write(data) // how merge conflicts looked before they were solved
		default:
			return "" // for example a split index, whose other half is elsewhere
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// varint reads a number and returns how many bytes it took, 0 if it is bad.
func varint(b []byte) (val, n int) {
	for n < len(b) && n < 5 {
		c := b[n]
		n++
		val = val<<7 | int(c&127)
		if c&128 == 0 {
			return val, n
		}
		val++
	}
	return 0, 0
}
