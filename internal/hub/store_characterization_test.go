package hub

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/nananek/quagent/internal/paths"
)

// TestNormalizePasskeyNameCharacterization は normalizePasskeyName の現行挙動を固定する。
// 制御文字 (改行・タブを含む) は除去し、前後の空白を落としてからルーン数で長さを測る。
func TestNormalizePasskeyNameCharacterization(t *testing.T) {
	long := strings.Repeat("あ", maxPasskeyNameRunes)
	for _, tc := range []struct {
		name    string
		in      string
		want    string
		wantErr error
	}{
		{"空", "", "", errPasskeyNameEmpty},
		{"空白のみ", " \t\r\n\u3000", "", errPasskeyNameEmpty},
		{"制御文字のみ", "\x00\x1f\x7f", "", errPasskeyNameEmpty},
		{"通常", "自宅の PC", "自宅の PC", nil},
		{"前後の空白を除去", "  ノート PC  ", "ノート PC", nil},
		{"全角空白を前後から除去", "\u3000ノート PC\u3000", "ノート PC", nil},
		{"内部の空白は保持", "a  b", "a  b", nil},
		{"NUL と制御文字を除去", "a\x00b\x1fc", "abc", nil},
		{"改行とタブは空白にならず除去", "a\nb\tc\r", "abc", nil},
		{"前後空白と制御文字が混在", "  \t自宅の PC\n ", "自宅の PC", nil},
		{"上限ちょうど (マルチバイト)", long, long, nil},
		{"上限+1 (マルチバイト)", long + "あ", "", errPasskeyNameTooLong},
		{"上限ちょうど (ASCII)", strings.Repeat("a", maxPasskeyNameRunes), strings.Repeat("a", maxPasskeyNameRunes), nil},
		{"上限+1 (ASCII)", strings.Repeat("a", maxPasskeyNameRunes+1), "", errPasskeyNameTooLong},
		{"制御文字を除いた結果が上限ちょうど", long + "\n", long, nil},
		{"前後空白を除いた結果が上限ちょうど", " " + long + " ", long, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizePasskeyName(tc.in)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("normalizePasskeyName(%q) のエラー = %v, want %v", tc.in, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("normalizePasskeyName(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestNormalizeTokenNameCharacterization は normalizeTokenName の現行挙動を固定する。
// 正規化の規則はパスキー名と同じで、返すエラーだけが異なる。
func TestNormalizeTokenNameCharacterization(t *testing.T) {
	long := strings.Repeat("あ", maxMCPTokenNameRunes)
	for _, tc := range []struct {
		name    string
		in      string
		want    string
		wantErr error
	}{
		{"空", "", "", errMCPTokenNameEmpty},
		{"空白のみ", " \t\r\n\u3000", "", errMCPTokenNameEmpty},
		{"制御文字のみ", "\x00\x1f\x7f", "", errMCPTokenNameEmpty},
		{"通常", "開発用 PC", "開発用 PC", nil},
		{"前後の空白を除去", "  開発用 PC  ", "開発用 PC", nil},
		{"全角空白を前後から除去", "\u3000開発用 PC\u3000", "開発用 PC", nil},
		{"内部の空白は保持", "a  b", "a  b", nil},
		{"NUL と制御文字を除去", "a\x00b\x1fc", "abc", nil},
		{"改行とタブは空白にならず除去", "a\nb\tc\r", "abc", nil},
		{"前後空白と制御文字が混在", "  \t開発用 PC\n ", "開発用 PC", nil},
		{"上限ちょうど (マルチバイト)", long, long, nil},
		{"上限+1 (マルチバイト)", long + "あ", "", errMCPTokenNameLong},
		{"上限ちょうど (ASCII)", strings.Repeat("a", maxMCPTokenNameRunes), strings.Repeat("a", maxMCPTokenNameRunes), nil},
		{"上限+1 (ASCII)", strings.Repeat("a", maxMCPTokenNameRunes+1), "", errMCPTokenNameLong},
		{"制御文字を除いた結果が上限ちょうど", long + "\n", long, nil},
		{"前後空白を除いた結果が上限ちょうど", " " + long + " ", long, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeTokenName(tc.in)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("normalizeTokenName(%q) のエラー = %v, want %v", tc.in, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("normalizeTokenName(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestCleanMetaCharacterization は cleanMeta の現行挙動を固定する。
// 改行とタブは空白に置き換え、それ以外の制御文字は除去し、長さを超えたら
// 切り詰めて末尾に省略記号を付け、最後に前後の空白を落とす。
func TestCleanMetaCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"空", "", 10, ""},
		{"空白と制御文字のみ", " \t\n\x00", 10, ""},
		{"通常", "repo/a", 20, "repo/a"},
		{"改行とタブは空白に置換", "a\nb\tc", 10, "a b c"},
		{"CR と制御文字は除去", "a\rb\x00c\x1fd", 10, "abcd"},
		{"DEL は除去", "a\x7fb", 10, "ab"},
		{"C1 制御文字はそのまま残る", "a\u0085b", 10, "a\u0085b"},
		{"前後の空白を除去", "  a b  ", 10, "a b"},
		{"全角空白を前後から除去", "\u3000a\u3000", 10, "a"},
		{"上限ちょうど", "あいう", 3, "あいう"},
		{"上限+1 で切り詰め", "あいうえ", 3, "あいう…"},
		{"ASCII を超えたら切り詰め", "abcdef", 3, "abc…"},
		{"制御文字を落としてから長さ判定", "a\x00bcd", 3, "abc…"},
		{"切り詰め後に前後空白を除去", " abcd", 3, "ab…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cleanMeta(tc.in, tc.max); got != tc.want {
				t.Errorf("cleanMeta(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
		})
	}
}

const testCredentialFileJSON = `{"version":1,"user":{"id":"AQID","name":"operator","display_name":"quagent 運用者","credentials":[]}}`

// TestOpenCredentialStoreCharacterization は認証情報ファイルの読み込み検証を固定する。
// 0600 なら読め、グループ・他の権限が付いたファイルは拒否する。壊れた JSON、
// 版の違い、空ファイルはエラーになる。
func TestOpenCredentialStoreCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content []byte
		perm    os.FileMode
		wantErr bool
	}{
		{"0600 で読める", []byte(testCredentialFileJSON), 0o600, false},
		{"0400 (所有者のみ) でも読める", []byte(testCredentialFileJSON), 0o400, false},
		{"0640 は拒否", []byte(testCredentialFileJSON), 0o640, true},
		{"0604 は拒否", []byte(testCredentialFileJSON), 0o604, true},
		{"0660 は拒否", []byte(testCredentialFileJSON), 0o660, true},
		{"壊れた JSON", []byte(`{"version":1`), 0o600, true},
		{"版が 2", []byte(`{"version":2,"user":{"id":"AQID"}}`), 0o600, true},
		{"版が 0", []byte(`{"user":{"id":"AQID"}}`), 0o600, true},
		{"空ファイル", []byte{}, 0o600, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hub-credentials.json")
			if err := os.WriteFile(path, tc.content, tc.perm); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, tc.perm); err != nil {
				t.Fatal(err)
			}
			st, err := openCredentialStore(path)
			if tc.wantErr {
				if err == nil {
					t.Fatal("読み込めるはずのないファイルを読み込めた")
				}
				return
			}
			if err != nil {
				t.Fatalf("読み込めない: %v", err)
			}
			if st == nil {
				t.Fatal("ストアが nil")
			}
		})
	}
}

// TestOpenCredentialStoreMissingFileCharacterization は存在しない認証情報ファイルが
// エラーではなく、ファイルを作らない空のストアになることを固定する。
func TestOpenCredentialStoreMissingFileCharacterization(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-credentials.json")
	st, err := openCredentialStore(path)
	if err != nil {
		t.Fatalf("存在しないファイルでエラーになった: %v", err)
	}
	u := st.user()
	if len(u.id) == 0 || u.name != operatorName || u.display != operatorDisplayName || len(u.creds) != 0 {
		t.Errorf("空のストアの中身がおかしい: id=%d name=%q display=%q creds=%d",
			len(u.id), u.name, u.display, len(u.creds))
	}
	if len(st.metas) != 0 {
		t.Errorf("空のストアのメタデータ = %v, want 空", st.metas)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("開いただけでファイルが作られた: %v", err)
	}
}

const testMCPTokensFileJSON = `{"version":1,"tokens":[]}`

// TestOpenMCPTokenStoreCharacterization は MCP トークンファイルの読み込み検証を固定する。
func TestOpenMCPTokenStoreCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content []byte
		perm    os.FileMode
		wantErr bool
	}{
		{"0600 で読める", []byte(testMCPTokensFileJSON), 0o600, false},
		{"0400 (所有者のみ) でも読める", []byte(testMCPTokensFileJSON), 0o400, false},
		{"0640 は拒否", []byte(testMCPTokensFileJSON), 0o640, true},
		{"0604 は拒否", []byte(testMCPTokensFileJSON), 0o604, true},
		{"0660 は拒否", []byte(testMCPTokensFileJSON), 0o660, true},
		{"壊れた JSON", []byte(`{"version":1`), 0o600, true},
		{"版が 2", []byte(`{"version":2,"tokens":[]}`), 0o600, true},
		{"版が 0", []byte(`{"tokens":[]}`), 0o600, true},
		{"空ファイル", []byte{}, 0o600, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hub-mcp-tokens.json")
			if err := os.WriteFile(path, tc.content, tc.perm); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, tc.perm); err != nil {
				t.Fatal(err)
			}
			st, err := openMCPTokenStore(path)
			if tc.wantErr {
				if err == nil {
					t.Fatal("読み込めるはずのないファイルを読み込めた")
				}
				return
			}
			if err != nil {
				t.Fatalf("読み込めない: %v", err)
			}
			if st == nil {
				t.Fatal("ストアが nil")
			}
		})
	}
}

// TestOpenMCPTokenStoreMissingFileCharacterization は存在しない MCP トークンファイルが
// エラーではなく、ファイルを作らない空のストアになることを固定する。
func TestOpenMCPTokenStoreMissingFileCharacterization(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-mcp-tokens.json")
	st, err := openMCPTokenStore(path)
	if err != nil {
		t.Fatalf("存在しないファイルでエラーになった: %v", err)
	}
	if list := st.list(); len(list) != 0 {
		t.Errorf("空のストアの一覧 = %+v, want 空", list)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("開いただけでファイルが作られた: %v", err)
	}
}

// TestCredentialStoreSaveFormatCharacterization は saveLocked が作るファイルの
// 権限・ディレクトリ権限・末尾改行・JSON の整形を固定する。
func TestCredentialStoreSaveFormatCharacterization(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "state")
	path := filepath.Join(dir, "hub-credentials.json")
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	st := &credentialStore{
		path:    path,
		userID:  []byte{1, 2, 3},
		name:    operatorName,
		display: operatorDisplayName,
		creds:   []webauthn.Credential{},
		metas: map[string]credentialMeta{
			"k": {Name: "PC", CreatedAt: &created},
		},
	}
	if err := st.saveLocked(); err != nil {
		t.Fatalf("保存できない: %v", err)
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("保存先ディレクトリの権限 = %04o, want 0700", perm)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("認証情報ファイルの権限 = %04o, want 0600", perm)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := `{
  "version": 1,
  "user": {
    "id": "AQID",
    "name": "operator",
    "display_name": "quagent 運用者",
    "credentials": [],
    "meta": {
      "k": {
        "name": "PC",
        "created_at": "2026-01-02T03:04:05Z"
      }
    }
  }
}
`
	if string(raw) != want {
		t.Errorf("保存内容が期待と違う:\n%s\nwant:\n%s", raw, want)
	}
	if !bytes.HasSuffix(raw, []byte("\n")) || bytes.HasSuffix(raw, []byte("\n\n")) {
		t.Errorf("末尾改行が 1 つではない: %q", raw[len(raw)-2:])
	}

	// 保存した内容を読み戻せる。
	st2, err := openCredentialStore(path)
	if err != nil {
		t.Fatalf("読み戻せない: %v", err)
	}
	u := st2.user()
	if !bytes.Equal(u.id, []byte{1, 2, 3}) || u.name != operatorName || u.display != operatorDisplayName {
		t.Errorf("読み戻した利用者が違う: id=%v name=%q display=%q", u.id, u.name, u.display)
	}
	meta, ok := st2.metas["k"]
	if !ok || meta.Name != "PC" || meta.CreatedAt == nil || !meta.CreatedAt.Equal(created) {
		t.Errorf("読み戻したメタデータが違う: %+v (ok=%v)", meta, ok)
	}
}

// TestMCPTokenStoreSaveFormatCharacterization は MCP トークンの saveLocked が作る
// ファイルの権限・ディレクトリ権限・末尾改行・JSON の整形を固定する。
func TestMCPTokenStoreSaveFormatCharacterization(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "state")
	path := filepath.Join(dir, "hub-mcp-tokens.json")
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	st := &mcpTokenStore{
		path: path,
		tokens: []mcpToken{{
			ID:        "id-1",
			Name:      "開発用",
			Hash:      "abc123",
			Prefix:    "quagent-mcp-abcdefgh",
			CreatedAt: created,
		}},
	}
	if err := st.saveLocked(); err != nil {
		t.Fatalf("保存できない: %v", err)
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("保存先ディレクトリの権限 = %04o, want 0700", perm)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("MCP トークンファイルの権限 = %04o, want 0600", perm)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := `{
  "version": 1,
  "tokens": [
    {
      "id": "id-1",
      "name": "開発用",
      "hash": "abc123",
      "prefix": "quagent-mcp-abcdefgh",
      "created_at": "2026-01-02T03:04:05Z"
    }
  ]
}
`
	if string(raw) != want {
		t.Errorf("保存内容が期待と違う:\n%s\nwant:\n%s", raw, want)
	}
	if !bytes.HasSuffix(raw, []byte("\n")) || bytes.HasSuffix(raw, []byte("\n\n")) {
		t.Errorf("末尾改行が 1 つではない: %q", raw[len(raw)-2:])
	}

	// 保存した内容を読み戻せる。
	st2, err := openMCPTokenStore(path)
	if err != nil {
		t.Fatalf("読み戻せない: %v", err)
	}
	list := st2.list()
	if len(list) != 1 {
		t.Fatalf("読み戻した件数 = %d, want 1", len(list))
	}
	got := list[0]
	if got.ID != "id-1" || got.Name != "開発用" || got.Prefix != "quagent-mcp-abcdefgh" || !got.CreatedAt.Equal(created) {
		t.Errorf("読み戻したメタデータが違う: %+v", got)
	}
	if len(st2.tokens) != 1 || st2.tokens[0].Hash != "abc123" {
		t.Errorf("読み戻したハッシュが違う: %+v", st2.tokens)
	}
}

// TestStoresReplaceExistingFileCharacterization は既存ファイルがある状態でも
// saveLocked が内容を置き換え、権限を 0600 に戻すことを固定する。
func TestStoresReplaceExistingFileCharacterization(t *testing.T) {
	t.Run("認証情報", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "hub-credentials.json")
		if err := os.WriteFile(path, []byte("古い内容\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		st := &credentialStore{
			path:    path,
			userID:  []byte{1, 2, 3},
			name:    operatorName,
			display: operatorDisplayName,
			creds:   []webauthn.Credential{},
			metas:   map[string]credentialMeta{},
		}
		if err := st.saveLocked(); err != nil {
			t.Fatalf("保存できない: %v", err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte("古い内容")) {
			t.Errorf("既存の内容が残っている: %s", raw)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("置き換え後の権限 = %04o, want 0600", perm)
		}
		if _, err := openCredentialStore(path); err != nil {
			t.Errorf("置き換えたファイルを読み込めない: %v", err)
		}
	})

	t.Run("MCP トークン", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "hub-mcp-tokens.json")
		if err := os.WriteFile(path, []byte("古い内容\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		st := &mcpTokenStore{path: path, tokens: []mcpToken{}}
		if err := st.saveLocked(); err != nil {
			t.Fatalf("保存できない: %v", err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte("古い内容")) {
			t.Errorf("既存の内容が残っている: %s", raw)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("置き換え後の権限 = %04o, want 0600", perm)
		}
		if _, err := openMCPTokenStore(path); err != nil {
			t.Errorf("置き換えたファイルを読み込めない: %v", err)
		}
	})
}

// TestMCPNotifySecretPermissionCharacterization は秘密ファイルの読み込み時権限チェックを
// 固定する。所有者のみの権限は通り、グループ・他の権限が付くとエラーになる。
func TestMCPNotifySecretPermissionCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name   string
		perm   os.FileMode
		wantOK bool
	}{
		{"0600 で読める", 0o600, true},
		{"0400 (所有者のみ) でも読める", 0o400, true},
		{"0644 は拒否", 0o644, false},
		{"0640 は拒否", 0o640, false},
		{"0604 は拒否", 0o604, false},
		{"0660 は拒否", 0o660, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			path := paths.HubMCPNotifySecret()
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("  secret-value\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, tc.perm); err != nil {
				t.Fatal(err)
			}
			got, err := loadOrCreateMCPNotifySecret()
			if tc.wantOK {
				if err != nil {
					t.Fatalf("読めない: %v", err)
				}
				if got != "secret-value" {
					t.Errorf("秘密 = %q, want secret-value", got)
				}
				return
			}
			if err == nil {
				t.Fatalf("権限 %04o の秘密ファイルを読み込めてしまった", tc.perm)
			}
		})
	}
}
