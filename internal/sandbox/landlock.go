package sandbox

import (
	"encoding/binary"
	"fmt"
	"sort"
	"unsafe"

	"golang.org/x/sys/unix"
)

// 値はカーネルの LANDLOCK_ACCESS_FS_*。ABI によっては使えないビットがあるので後で削る。
const (
	accessExecute    = uint64(unix.LANDLOCK_ACCESS_FS_EXECUTE)
	accessReadFile   = uint64(unix.LANDLOCK_ACCESS_FS_READ_FILE)
	accessReadDir    = uint64(unix.LANDLOCK_ACCESS_FS_READ_DIR)
	accessWriteFile  = uint64(unix.LANDLOCK_ACCESS_FS_WRITE_FILE)
	accessRemoveFile = uint64(unix.LANDLOCK_ACCESS_FS_REMOVE_FILE)
	accessRemoveDir  = uint64(unix.LANDLOCK_ACCESS_FS_REMOVE_DIR)
	accessMakeChar   = uint64(unix.LANDLOCK_ACCESS_FS_MAKE_CHAR)
	accessMakeDir    = uint64(unix.LANDLOCK_ACCESS_FS_MAKE_DIR)
	accessMakeReg    = uint64(unix.LANDLOCK_ACCESS_FS_MAKE_REG)
	accessMakeSock   = uint64(unix.LANDLOCK_ACCESS_FS_MAKE_SOCK)
	accessMakeFifo   = uint64(unix.LANDLOCK_ACCESS_FS_MAKE_FIFO)
	accessMakeBlock  = uint64(unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK)
	accessMakeSym    = uint64(unix.LANDLOCK_ACCESS_FS_MAKE_SYM)
	accessRefer      = uint64(unix.LANDLOCK_ACCESS_FS_REFER)    // ABI >= 2
	accessTruncate   = uint64(unix.LANDLOCK_ACCESS_FS_TRUNCATE) // ABI >= 3
)

const (
	accessRead      = accessExecute | accessReadFile | accessReadDir
	accessWriteBase = accessWriteFile | accessRemoveFile | accessRemoveDir |
		accessMakeChar | accessMakeDir | accessMakeReg | accessMakeSock |
		accessMakeFifo | accessMakeBlock | accessMakeSym
)

// landlockPathBeneath はカーネルの struct landlock_path_beneath_attr (12 バイト、
// packed) と同じ並び。Go の構造体は 16 バイトだが、カーネルは先頭 12 バイトだけを
// 読むので、フィールド位置が合っていればそのまま渡せる。
type landlockPathBeneath struct {
	AllowedAccess uint64
	ParentFd      int32
}

// landlockABI は対応している Landlock の ABI を返す。未対応なら 0。
func landlockABI() (int, error) {
	r1, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 {
		if errno == unix.ENOSYS || errno == unix.EOPNOTSUPP {
			return 0, nil
		}
		return 0, fmt.Errorf("Landlock の ABI を調べられない: %w", errno)
	}
	return int(r1), nil
}

func landlockWriteAccess(abi int) uint64 {
	a := accessWriteBase
	if abi >= 2 {
		a |= accessRefer
	}
	if abi >= 3 {
		a |= accessTruncate
	}
	return a
}

// applyLandlockRules は handled に含めた権利を、rules (path -> 許可する権利) の
// 下だけに許可する。handled に含まれない権利はデフォルトで許可される。
func applyLandlockRules(handled uint64, rules map[string]uint64, explicit bool) error {
	abi, err := landlockABI()
	if err != nil {
		return err
	}
	if abi < 1 {
		return fmt.Errorf("Landlock がこのカーネルでは使えない")
	}

	// ruleset_attr の大きさは ABI で変わる (net は ABI >= 4、scoped は ABI >= 6)。
	size := 8
	if abi >= 4 {
		size = 16
	}
	if abi >= 6 {
		size = 24
	}
	attr := make([]byte, size)
	binary.LittleEndian.PutUint64(attr[0:], handled)
	rfd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr[0])), uintptr(len(attr)), 0)
	if errno != 0 {
		return fmt.Errorf("Landlock の ruleset を作れない: %w", errno)
	}
	defer unix.Close(int(rfd))

	paths := make([]string, 0, len(rules))
	for p := range rules {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	fileRights := accessExecute | accessReadFile | accessWriteFile
	if abi >= 3 {
		fileRights |= accessTruncate
	}

	added := 0
	for _, p := range paths {
		if p == "" {
			continue
		}
		fd, err := unix.Open(p, unix.O_PATH|unix.O_CLOEXEC, 0)
		if err != nil {
			if err == unix.ENOENT || err == unix.ENOTDIR {
				if explicit {
					// 明示されたパスが無い。黙って落とすと関係ない権利まで
					// 止まったまま静かに起動してしまうのでエラーにする。
					return fmt.Errorf("Landlock: 指定されたパス %q が無い", p)
				}
				continue // 既定のパスは無いものを飛ばす
			}
			return fmt.Errorf("Landlock: %s を開けない: %w", p, err)
		}
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			unix.Close(fd)
			return fmt.Errorf("Landlock: %s を stat できない: %w", p, err)
		}
		allowed := rules[p] & handled
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			allowed &= fileRights
		}
		if allowed != 0 {
			rule := landlockPathBeneath{AllowedAccess: allowed, ParentFd: int32(fd)}
			_, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, rfd,
				unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&rule)), 0, 0, 0)
			if errno != 0 {
				unix.Close(fd)
				return fmt.Errorf("Landlock: %s に規則を足せない: %w", p, errno)
			}
			added++
		}
		unix.Close(fd)
	}
	if added == 0 {
		return fmt.Errorf("Landlock: 許可するパスが 1 つも無い")
	}
	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, rfd, 0, 0); errno != 0 {
		return fmt.Errorf("Landlock を効かせられない: %w", errno)
	}
	return nil
}

// applyLandlock は書き込み・作成・削除を paths の下だけに限る。読み取りは制限しない。
func applyLandlock(paths []string, explicit bool) error {
	abi, err := landlockABI()
	if err != nil {
		return err
	}
	if abi < 1 {
		return fmt.Errorf("Landlock がこのカーネルでは使えない")
	}
	handled := landlockWriteAccess(abi)
	rules := make(map[string]uint64, len(paths))
	for _, p := range paths {
		rules[p] = handled
	}
	return applyLandlockRules(handled, rules, explicit)
}

// applyLandlockReadWrite は読み取り・実行・書き込みを allowlist (readPaths /
// writePaths) の下だけに限る。writePaths は読み取り・実行も許可する。
// readPaths に無いパスは読み取りも実行もできない。
func applyLandlockReadWrite(readPaths, writePaths []string) error {
	abi, err := landlockABI()
	if err != nil {
		return err
	}
	if abi < 1 {
		return fmt.Errorf("Landlock がこのカーネルでは使えない")
	}
	handled := accessRead | landlockWriteAccess(abi)
	rules := make(map[string]uint64)
	for _, p := range readPaths {
		if p == "" {
			continue
		}
		rules[p] |= accessRead
	}
	write := accessRead | landlockWriteAccess(abi)
	for _, p := range writePaths {
		if p == "" {
			continue
		}
		rules[p] |= write
	}
	return applyLandlockRules(handled, rules, false)
}

// ApplyLandlock は書き込み・作成・削除を paths の下だけに限る。
func ApplyLandlock(paths []string, explicit bool) error {
	return applyLandlock(paths, explicit)
}

// ApplyLandlockReadWrite は読み取り・実行・書き込みを allowlist の下だけに限る。
func ApplyLandlockReadWrite(readPaths, writePaths []string) error {
	return applyLandlockReadWrite(readPaths, writePaths)
}
