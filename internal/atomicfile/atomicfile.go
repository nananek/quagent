// Package atomicfile は一時ファイルを経由してファイルを原子的に置き換える
// 書き込みと、秘密ファイルの権限検査を提供する。
package atomicfile

import (
	"fmt"
	"os"
	"path/filepath"
)

// Op は原子的な書き込みのどの段階で失敗したかを表す。
type Op int

const (
	OpMkdir Op = iota
	OpCreateTemp
	OpChmod
	OpWrite
	OpSync
	OpClose
	OpRename
)

// Error は失敗した段階と元のエラーを保持する。
type Error struct {
	Op  Op
	Err error
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// WriteOptions は書き込み先ディレクトリと一時ファイル名の設定。
type WriteOptions struct {
	DirPerm     os.FileMode
	TempPattern string
}

// WriteFile は data を perm の一時ファイルに書いてから path へ置き換える。
// 親ディレクトリは DirPerm で作る。
func WriteFile(path string, data []byte, perm os.FileMode, opts WriteOptions) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, opts.DirPerm); err != nil {
		return &Error{Op: OpMkdir, Err: err}
	}
	f, err := os.CreateTemp(dir, opts.TempPattern)
	if err != nil {
		return &Error{Op: OpCreateTemp, Err: err}
	}
	tmp := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}
	if err := f.Chmod(perm); err != nil {
		cleanup()
		return &Error{Op: OpChmod, Err: err}
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return &Error{Op: OpWrite, Err: err}
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return &Error{Op: OpSync, Err: err}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return &Error{Op: OpClose, Err: err}
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return &Error{Op: OpRename, Err: err}
	}
	return nil
}

// CheckNotWorldAccessible は perm にグループまたは他のユーザーの権限が
// 付いていないことを確かめる。
func CheckNotWorldAccessible(perm os.FileMode) error {
	if perm&0o077 != 0 {
		return fmt.Errorf("権限が広すぎる (%04o): 0600 にしてください", perm)
	}
	return nil
}
