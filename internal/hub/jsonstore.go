package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/nananek/quagent/internal/atomicfile"
)

type jsonStoreErrorKind int

const (
	jsonStoreReadError jsonStoreErrorKind = iota
	jsonStoreStatError
	jsonStorePermError
	jsonStoreDecodeError
	jsonStoreVersionError
)

type jsonStoreError struct {
	kind    jsonStoreErrorKind
	path    string
	perm    os.FileMode
	version int
	err     error
}

func (e *jsonStoreError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return "JSON ストアの読み込みに失敗した"
}

func (e *jsonStoreError) Unwrap() error { return e.err }

// readJSONStore は JSON ファイルを読み、権限 (所有者のみ) と版を検査して
// dst へ展開する。ファイルごとに異なるエラー文言は呼び出し側で組み立てる。
func readJSONStore(path string, version int, dst any, currentVersion func() int) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return &jsonStoreError{kind: jsonStoreReadError, path: path, err: err}
	}
	info, err := os.Stat(path)
	if err != nil {
		return &jsonStoreError{kind: jsonStoreStatError, path: path, err: err}
	}
	perm := info.Mode().Perm()
	if err := atomicfile.CheckNotWorldAccessible(perm); err != nil {
		return &jsonStoreError{kind: jsonStorePermError, path: path, perm: perm}
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return &jsonStoreError{kind: jsonStoreDecodeError, path: path, err: err}
	}
	if v := currentVersion(); v != version {
		return &jsonStoreError{kind: jsonStoreVersionError, path: path, version: v}
	}
	return nil
}

func credentialStoreReadError(path string, err error) error {
	var se *jsonStoreError
	if !errors.As(err, &se) {
		return err
	}
	switch se.kind {
	case jsonStoreReadError:
		return fmt.Errorf("認証情報ファイルを読めない (%s): %w", path, se.err)
	case jsonStoreStatError:
		return fmt.Errorf("認証情報ファイルを調べられない (%s): %w", path, se.err)
	case jsonStorePermError:
		return fmt.Errorf("認証情報ファイルの権限が広すぎる (%04o): 0600 にしてください (%s)", se.perm, path)
	case jsonStoreDecodeError:
		return fmt.Errorf("認証情報ファイルが壊れている (%s): %w", path, se.err)
	case jsonStoreVersionError:
		return fmt.Errorf("認証情報ファイルの版が対応していない (%d): %s", se.version, path)
	}
	return err
}

func mcpTokenStoreReadError(path string, err error) error {
	var se *jsonStoreError
	if !errors.As(err, &se) {
		return err
	}
	switch se.kind {
	case jsonStoreReadError:
		return fmt.Errorf("MCP トークンファイルを読めない (%s): %w", path, se.err)
	case jsonStoreStatError:
		return fmt.Errorf("MCP トークンファイルを調べられない (%s): %w", path, se.err)
	case jsonStorePermError:
		return fmt.Errorf("MCP トークンファイルの権限が広すぎる (%04o): 0600 にしてください (%s)", se.perm, path)
	case jsonStoreDecodeError:
		return fmt.Errorf("MCP トークンファイルが壊れている (%s): %w", path, se.err)
	case jsonStoreVersionError:
		return fmt.Errorf("MCP トークンファイルの版が対応していない (%d): %s", se.version, path)
	}
	return err
}
