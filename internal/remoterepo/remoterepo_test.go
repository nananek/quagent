package remoterepo

import (
	"strings"
	"testing"
)

// TestParseURLCharacterization は ParseURL の現行挙動を固定する。
func TestParseURLCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		want    Ref
		wantErr bool
	}{
		{
			name: "https 正常形",
			raw:  "https://github.com/org/repo.git",
			want: Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "https 大文字 scheme・ホスト・既定ポート・末尾スラッシュ",
			raw:  "HTTPS://GitHub.COM:443/Org/Repo.git/",
			want: Ref{Scheme: "https", HostKey: "github.com", Path: "Org/Repo"},
		},
		{
			name: "https 非既定ポート",
			raw:  "https://gitea.example.com:8443/org/repo",
			want: Ref{Scheme: "https", HostKey: "gitea.example.com:8443", Path: "org/repo"},
		},
		{
			name: "https ホスト末尾ドット",
			raw:  "https://github.com./org/repo",
			want: Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "https IPv6 既定ポート省略と小文字化",
			raw:  "https://[2001:DB8::1]:443/org/repo.git",
			want: Ref{Scheme: "https", HostKey: "[2001:db8::1]", Path: "org/repo"},
		},
		{
			name: "https IPv6 非既定ポート",
			raw:  "https://[2001:db8::1]:8443/org/repo",
			want: Ref{Scheme: "https", HostKey: "[2001:db8::1]:8443", Path: "org/repo"},
		},
		{
			name: "https ホスト直後の二重スラッシュは先頭を落とす",
			raw:  "https://github.com//org/repo",
			want: Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "https 末尾スラッシュ",
			raw:  "https://github.com/org/repo/",
			want: Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "ssh 正常形",
			raw:  "ssh://git@github.com/org/repo.git",
			want: Ref{Scheme: "ssh", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "ssh 既定ポート省略",
			raw:  "ssh://git@github.com:22/org/repo.git",
			want: Ref{Scheme: "ssh", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "ssh 非既定ポート",
			raw:  "ssh://git@gitea.example.com:2222/org/repo",
			want: Ref{Scheme: "ssh", HostKey: "gitea.example.com:2222", Path: "org/repo"},
		},
		{
			name: "ssh ユーザーなし",
			raw:  "ssh://github.com/org/repo",
			want: Ref{Scheme: "ssh", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "ssh IPv6 既定ポート省略",
			raw:  "ssh://git@[2001:DB8::1]:22/org/repo",
			want: Ref{Scheme: "ssh", HostKey: "[2001:db8::1]", Path: "org/repo"},
		},
		{
			name: "scp 正常形",
			raw:  "git@github.com:org/repo.git",
			want: Ref{Scheme: "ssh", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "scp 大文字ホストと末尾ドット",
			raw:  "git@GitHub.COM.:org/repo",
			want: Ref{Scheme: "ssh", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name:    "scp IPv6 角括弧は最初のコロンで区切られて拒否",
			raw:     "git@[2001:DB8::1]:org/repo",
			wantErr: true,
		},
		{
			name: "scp パス先頭スラッシュ",
			raw:  "git@github.com:/org/repo",
			want: Ref{Scheme: "ssh", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "file 絶対パス",
			raw:  "file:///quagent-characterization-nonexistent/allowed/repo.git",
			want: Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed/repo.git"},
		},
		{
			name: "file localhost",
			raw:  "file://localhost/quagent-characterization-nonexistent/allowed/repo.git",
			want: Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed/repo.git"},
		},
		{
			name: "file 大文字 LOCALHOST",
			raw:  "file://LOCALHOST/quagent-characterization-nonexistent/allowed/repo.git",
			want: Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed/repo.git"},
		},
		{
			name: "file パス .. を正規化",
			raw:  "file:///quagent-characterization-nonexistent/a/../b/repo.git",
			want: Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/b/repo.git"},
		},
		{
			name: "file パス二重スラッシュを正規化",
			raw:  "file:///quagent-characterization-nonexistent//allowed/repo.git",
			want: Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed/repo.git"},
		},
		{
			name: "前後の空白を除去",
			raw:  "  https://github.com/org/repo.git  ",
			want: Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name:    "空",
			raw:     "",
			wantErr: true,
		},
		{
			name:    "空白のみ",
			raw:     "   ",
			wantErr: true,
		},
		{
			name:    "先頭が -",
			raw:     "-https://github.com/org/repo.git",
			wantErr: true,
		},
		{
			name:    "scp で先頭が -",
			raw:     "-git@github.com:org/repo",
			wantErr: true,
		},
		{
			name:    "制御文字 NUL",
			raw:     "https://github.com/org/\x00repo",
			wantErr: true,
		},
		{
			name:    "制御文字 改行",
			raw:     "https://github.com/org/re\npo",
			wantErr: true,
		},
		{
			name:    "制御文字 タブ",
			raw:     "https://github.com/org/\trepo",
			wantErr: true,
		},
		{
			name:    "制御文字 DEL",
			raw:     "https://github.com/org/\x7frepo",
			wantErr: true,
		},
		{
			name:    "https userinfo 資格情報",
			raw:     "https://user:secret@github.com/org/repo.git",
			wantErr: true,
		},
		{
			name:    "https userinfo ユーザー名のみ",
			raw:     "https://token@github.com/org/repo.git",
			wantErr: true,
		},
		{
			name:    "ssh パスワード付き",
			raw:     "ssh://git:secret@github.com/org/repo.git",
			wantErr: true,
		},
		{
			name:    "ssh 空のパスワード区切り",
			raw:     "ssh://git:@github.com/org/repo",
			wantErr: true,
		},
		{
			name:    "ssh 空ユーザー名",
			raw:     "ssh://@github.com/org/repo",
			wantErr: true,
		},
		{
			name:    "scp user:pass@",
			raw:     "git:secret@github.com:org/repo.git",
			wantErr: true,
		},
		{
			name:    "scp ユーザーにスラッシュ",
			raw:     "git/foo@github.com:org/repo",
			wantErr: true,
		},
		{
			name:    "scp user 無し",
			raw:     "github.com:owner/repo",
			wantErr: true,
		},
		{
			name:    "http scheme",
			raw:     "http://github.com/org/repo.git",
			wantErr: true,
		},
		{
			name:    "git scheme",
			raw:     "git://github.com/org/repo.git",
			wantErr: true,
		},
		{
			name:    "未対応 scheme",
			raw:     "ext::sh -c id",
			wantErr: true,
		},
		{
			name:    "query 付き https",
			raw:     "https://github.com/org/repo.git?token=secret",
			wantErr: true,
		},
		{
			name:    "fragment 付き https",
			raw:     "https://github.com/org/repo.git#frag",
			wantErr: true,
		},
		{
			name:    "query と fragment 付き https",
			raw:     "https://github.com/org/repo.git?x=1#frag",
			wantErr: true,
		},
		{
			name:    "ForceQuery 末尾 ? 付き https",
			raw:     "https://github.com/org/repo?",
			wantErr: true,
		},
		{
			name:    "ForceQuery 末尾 ? 付き file",
			raw:     "file:///quagent-characterization-nonexistent/repo?",
			wantErr: true,
		},
		{
			name:    "パス ..",
			raw:     "https://github.com/org/../other.git",
			wantErr: true,
		},
		{
			name:    "パス . セグメント",
			raw:     "https://github.com/org/./repo.git",
			wantErr: true,
		},
		{
			name:    "パス内部の二重スラッシュ",
			raw:     "https://github.com/org//repo.git",
			wantErr: true,
		},
		{
			name:    "リポジトリパスが空",
			raw:     "https://github.com/",
			wantErr: true,
		},
		{
			name:    "ホストが空",
			raw:     "https:///org/repo.git",
			wantErr: true,
		},
		{
			name:    "ポートが数値でない",
			raw:     "https://github.com:abc/org/repo",
			wantErr: true,
		},
		{
			name:    "ポート 0",
			raw:     "https://github.com:0/org/repo",
			wantErr: true,
		},
		{
			name:    "ポート上限超過",
			raw:     "https://github.com:65536/org/repo",
			wantErr: true,
		},
		{
			name:    "ホスト先頭ドット",
			raw:     "https://.github.com/org/repo",
			wantErr: true,
		},
		{
			name:    "ホストに ..",
			raw:     "https://github..com/org/repo",
			wantErr: true,
		},
		{
			name:    "scp @ なし",
			raw:     "github.com/org/repo",
			wantErr: true,
		},
		{
			name:    "scp : なし",
			raw:     "git@github.com/org/repo",
			wantErr: true,
		},
		{
			name:    "scp パスが空",
			raw:     "git@github.com:",
			wantErr: true,
		},
		{
			name:    "scp パスが : 始まり",
			raw:     "git@github.com::org/repo",
			wantErr: true,
		},
		{
			name:    "scp パス内部の二重スラッシュ",
			raw:     "git@github.com:org//repo",
			wantErr: true,
		},
		{
			name:    "scp パス ..",
			raw:     "git@github.com:org/../repo.git",
			wantErr: true,
		},
		{
			name:    "file ホスト部あり",
			raw:     "file://example.com/quagent-characterization-nonexistent/repo.git",
			wantErr: true,
		},
		{
			name:    "file 相対パス",
			raw:     "file://relative/repo.git",
			wantErr: true,
		},
		{
			name:    "file userinfo",
			raw:     "file://user:secret@localhost/quagent-characterization-nonexistent/repo.git",
			wantErr: true,
		},
		{
			name:    "file パスが空",
			raw:     "file://localhost",
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseURL(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseURL(%q) = %+v, want error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseURL(%q) のエラー = %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("ParseURL(%q) = %+v, want %+v", tc.raw, got, tc.want)
			}
		})
	}
}

// TestParseRuleCharacterization は ParseRule の現行挙動を固定する。
func TestParseRuleCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entry   string
		want    Rule
		wantErr bool
	}{
		{
			name:  "ホストのみ",
			entry: "github.com",
			want:  Rule{Host: "github.com"},
		},
		{
			name:  "前後空白・大文字・末尾ドット",
			entry: "  GitHub.COM.  ",
			want:  Rule{Host: "github.com"},
		},
		{
			name:  "既定ポート 443 を省略",
			entry: "github.com:443",
			want:  Rule{Host: "github.com"},
		},
		{
			name:  "既定ポート 22 を省略",
			entry: "github.com:22",
			want:  Rule{Host: "github.com"},
		},
		{
			name:  "既定ポート 80 を省略",
			entry: "github.com:80",
			want:  Rule{Host: "github.com"},
		},
		{
			name:  "非既定ポート",
			entry: "github.com:8443",
			want:  Rule{Host: "github.com:8443"},
		},
		{
			name:  "ホストとパス接頭辞",
			entry: "github.com/org/prefix",
			want:  Rule{Host: "github.com", Path: "org/prefix"},
		},
		{
			name:  "パスの大文字と .git と末尾スラッシュ",
			entry: "example.com/Org/Repo.git/",
			want:  Rule{Host: "example.com", Path: "Org/Repo"},
		},
		{
			name:  "ホスト直後の二重スラッシュ",
			entry: "example.com//org",
			want:  Rule{Host: "example.com", Path: "org"},
		},
		{
			name:  "ホスト末尾スラッシュ",
			entry: "github.com/",
			want:  Rule{Host: "github.com"},
		},
		{
			name:  "scheme 接頭辞 https",
			entry: "https://github.com/org/prefix",
			want:  Rule{Host: "github.com", Path: "org/prefix"},
		},
		{
			name:  "scheme 接頭辞 https 非既定ポート",
			entry: "https://github.com:8443/org/prefix",
			want:  Rule{Host: "github.com:8443", Path: "org/prefix"},
		},
		{
			name:  "scheme 接頭辞 https 既定ポート",
			entry: "https://github.com:443/org",
			want:  Rule{Host: "github.com", Path: "org"},
		},
		{
			name:  "scheme 接頭辞 ssh",
			entry: "ssh://github.com/org/prefix",
			want:  Rule{Host: "github.com", Path: "org/prefix"},
		},
		{
			name:  "scheme 大文字とホスト大文字",
			entry: "HTTPS://GitHub.COM/Org",
			want:  Rule{Host: "github.com", Path: "Org"},
		},
		{
			name:  "IPv6 角括弧",
			entry: "[2001:DB8::1]",
			want:  Rule{Host: "[2001:db8::1]"},
		},
		{
			name:  "IPv6 角括弧と非既定ポート",
			entry: "[2001:db8::1]:8443",
			want:  Rule{Host: "[2001:db8::1]:8443"},
		},
		{
			name:  "IPv6 角括弧と既定ポート",
			entry: "[2001:db8::1]:22",
			want:  Rule{Host: "[2001:db8::1]"},
		},
		{
			name:  "IPv6 角括弧なし",
			entry: "2001:db8::1",
			want:  Rule{Host: "[2001:db8::1]"},
		},
		{
			name:  "scheme 付き IPv6",
			entry: "https://[2001:DB8::1]/org",
			want:  Rule{Host: "[2001:db8::1]", Path: "org"},
		},
		{
			name:  "file 絶対パス",
			entry: "file:///quagent-characterization-nonexistent/allowed",
			want:  Rule{File: "/quagent-characterization-nonexistent/allowed"},
		},
		{
			name:  "file localhost",
			entry: "file://localhost/quagent-characterization-nonexistent/allowed",
			want:  Rule{File: "/quagent-characterization-nonexistent/allowed"},
		},
		{
			name:  "file 大文字 LOCALHOST",
			entry: "file://LOCALHOST/quagent-characterization-nonexistent/allowed",
			want:  Rule{File: "/quagent-characterization-nonexistent/allowed"},
		},
		{
			name:  "file パス .. を正規化",
			entry: "file:///quagent-characterization-nonexistent/a/../allowed",
			want:  Rule{File: "/quagent-characterization-nonexistent/allowed"},
		},
		{
			name:  "file パス二重スラッシュを正規化",
			entry: "file:///quagent-characterization-nonexistent//allowed",
			want:  Rule{File: "/quagent-characterization-nonexistent/allowed"},
		},
		{
			name:  "file 末尾スラッシュを正規化",
			entry: "file:///quagent-characterization-nonexistent/allowed/",
			want:  Rule{File: "/quagent-characterization-nonexistent/allowed"},
		},
		{
			name:  "file ルート",
			entry: "file:///",
			want:  Rule{File: "/"},
		},
		{
			name:    "空",
			entry:   "",
			wantErr: true,
		},
		{
			name:    "空白のみ",
			entry:   "   ",
			wantErr: true,
		},
		{
			name:    "先頭が -",
			entry:   "-github.com",
			wantErr: true,
		},
		{
			name:    "制御文字 NUL",
			entry:   "github.com\x00",
			wantErr: true,
		},
		{
			name:    "制御文字 改行",
			entry:   "git\nhub.com",
			wantErr: true,
		},
		{
			name:    "制御文字 タブ",
			entry:   "git\thub.com",
			wantErr: true,
		},
		{
			name:    "資格情報 @ のみ",
			entry:   "git@github.com",
			wantErr: true,
		},
		{
			name:    "資格情報 user:pass@",
			entry:   "git:secret@github.com",
			wantErr: true,
		},
		{
			name:    "scheme 付き資格情報 ユーザー名",
			entry:   "https://git@github.com/org",
			wantErr: true,
		},
		{
			name:    "scheme 付き資格情報 パスワード",
			entry:   "ssh://git:secret@github.com/org",
			wantErr: true,
		},
		{
			name:    "query 付き https",
			entry:   "https://github.com/org?token=secret",
			wantErr: true,
		},
		{
			name:    "fragment 付き https",
			entry:   "https://github.com/org#frag",
			wantErr: true,
		},
		{
			name:    "ForceQuery 末尾 ? 付き https",
			entry:   "https://github.com/org?",
			wantErr: true,
		},
		{
			name:    "ForceQuery 末尾 ? 付き ホストのみ",
			entry:   "https://github.com/?",
			wantErr: true,
		},
		{
			name:    "未対応 scheme http",
			entry:   "http://github.com/org",
			wantErr: true,
		},
		{
			name:    "未対応 scheme ftp",
			entry:   "ftp://github.com/org",
			wantErr: true,
		},
		{
			name:    "file ホスト部あり",
			entry:   "file://example.com/quagent-characterization-nonexistent",
			wantErr: true,
		},
		{
			name:    "file 相対パス",
			entry:   "file://relative/quagent-characterization-nonexistent",
			wantErr: true,
		},
		{
			name:    "file userinfo",
			entry:   "file://user:secret@localhost/quagent-characterization-nonexistent",
			wantErr: true,
		},
		{
			name:    "file パスが空",
			entry:   "file://localhost",
			wantErr: true,
		},
		{
			name:    "ホストが空",
			entry:   "/",
			wantErr: true,
		},
		{
			name:    "ポートが数値でない",
			entry:   "github.com:abc",
			wantErr: true,
		},
		{
			name:    "ポートが空",
			entry:   "github.com:",
			wantErr: true,
		},
		{
			name:    "ホストが空でポートあり",
			entry:   ":443",
			wantErr: true,
		},
		{
			name:    "ポート 0",
			entry:   "github.com:0",
			wantErr: true,
		},
		{
			name:    "ポート上限超過",
			entry:   "github.com:65536",
			wantErr: true,
		},
		{
			name:    "ホスト先頭ドット",
			entry:   ".github.com",
			wantErr: true,
		},
		{
			name:    "ホストに ..",
			entry:   "github..com",
			wantErr: true,
		},
		{
			name:    "ホストに不正文字",
			entry:   "github.com!",
			wantErr: true,
		},
		{
			name:    "IPv6 角括弧の閉じ忘れ",
			entry:   "[2001:db8::1",
			wantErr: true,
		},
		{
			name:    "角括弧なしの複数コロンで IP でない",
			entry:   "a:b:c",
			wantErr: true,
		},
		{
			name:    "パス ..",
			entry:   "github.com/org/../x",
			wantErr: true,
		},
		{
			name:    "パス . セグメント",
			entry:   "github.com/org/./x",
			wantErr: true,
		},
		{
			name:    "パス内部の二重スラッシュ",
			entry:   "github.com/org//x",
			wantErr: true,
		},
		{
			name:    "パスにバックスラッシュ",
			entry:   "github.com/org\\x",
			wantErr: true,
		},
		{
			name:    "パスに空白",
			entry:   "github.com/org x",
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseRule(tc.entry)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseRule(%q) = %+v, want error", tc.entry, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseRule(%q) のエラー = %v", tc.entry, err)
			}
			if got != tc.want {
				t.Errorf("ParseRule(%q) = %+v, want %+v", tc.entry, got, tc.want)
			}
		})
	}
}

// TestParseRuleHostPortCharacterization は parseRuleHostPort の現行挙動を固定する。
func TestParseRuleHostPortCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name     string
		in       string
		wantHost string
		wantPort string
		wantErr  bool
	}{
		{name: "ホストのみ", in: "github.com", wantHost: "github.com"},
		{name: "前後空白を除去", in: "  github.com  ", wantHost: "github.com"},
		{name: "ホストとポート", in: "github.com:8443", wantHost: "github.com", wantPort: "8443"},
		{name: "IPv6 角括弧", in: "[::1]", wantHost: "::1"},
		{name: "IPv6 角括弧とポート", in: "[::1]:8443", wantHost: "::1", wantPort: "8443"},
		{name: "IPv6 角括弧なし", in: "::1", wantHost: "::1"},
		{name: "IPv6 角括弧なし完全形", in: "2001:db8::1", wantHost: "2001:db8::1"},
		{name: "空", in: "", wantErr: true},
		{name: "空白のみ", in: "   ", wantErr: true},
		{name: "ポートが空", in: "github.com:", wantErr: true},
		{name: "ホストが空", in: ":443", wantErr: true},
		{name: "ポートが数値でない", in: "github.com:abc", wantErr: true},
		{name: "ポート 0 は数値として通る", in: "github.com:0", wantHost: "github.com", wantPort: "0"},
		{name: "ポート上限超過は数値として通る", in: "github.com:65536", wantHost: "github.com", wantPort: "65536"},
		{name: "角括弧の閉じ忘れ", in: "[::1", wantErr: true},
		{name: "角括弧の後ろに余分な文字", in: "[::1]x", wantErr: true},
		{name: "角括弧なしの複数コロンで IP でない", in: "a:b:c", wantErr: true},
		{name: "IPv6 角括弧でポートが数値でない", in: "[::1]:abc", wantHost: "::1", wantPort: "abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host, port, err := parseRuleHostPort(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseRuleHostPort(%q) = (%q, %q), want error", tc.in, host, port)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseRuleHostPort(%q) のエラー = %v", tc.in, err)
			}
			if host != tc.wantHost || port != tc.wantPort {
				t.Errorf("parseRuleHostPort(%q) = (%q, %q), want (%q, %q)", tc.in, host, port, tc.wantHost, tc.wantPort)
			}
		})
	}
}

// TestNormalizeHostPortCharacterization は normalizeHostPort の現行挙動を固定する。
func TestNormalizeHostPortCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name    string
		host    string
		port    string
		defPort string
		rule    bool
		want    string
		wantErr bool
	}{
		{name: "小文字化と末尾ドット除去", host: "GitHub.COM.", want: "github.com"},
		{name: "前後空白を除去", host: "  GitHub.COM  ", want: "github.com"},
		{name: "rule 既定ポート 22 省略", host: "example.com", port: "22", rule: true, want: "example.com"},
		{name: "rule 既定ポート 443 省略", host: "example.com", port: "443", rule: true, want: "example.com"},
		{name: "rule 既定ポート 80 省略", host: "example.com", port: "80", rule: true, want: "example.com"},
		{name: "rule 先頭ゼロの既定ポート省略", host: "example.com", port: "0443", rule: true, want: "example.com"},
		{name: "rule 非既定ポート", host: "example.com", port: "8443", rule: true, want: "example.com:8443"},
		{name: "rule ポートの前後空白と先頭ゼロ", host: "example.com", port: " 08443 ", rule: true, want: "example.com:8443"},
		{name: "remote 既定ポート一致で省略", host: "example.com", port: "443", defPort: "443", want: "example.com"},
		{name: "remote 先頭ゼロの既定ポート一致で省略", host: "example.com", port: "0443", defPort: "443", want: "example.com"},
		{name: "remote 既定ポート不一致は残す", host: "example.com", port: "22", defPort: "443", want: "example.com:22"},
		{name: "IPv6 ポートなし", host: "::1", want: "[::1]"},
		{name: "IPv6 既定ポート省略", host: "2001:db8::1", port: "22", defPort: "22", want: "[2001:db8::1]"},
		{name: "IPv6 非既定ポート", host: "2001:db8::1", port: "2222", defPort: "22", want: "[2001:db8::1]:2222"},
		{name: "IPv6 大文字小文字をそろえる", host: "2001:DB8::1", want: "[2001:db8::1]"},
		{name: "ホストが空", host: "", wantErr: true},
		{name: "空白のみのホスト", host: "   ", wantErr: true},
		{name: "ホストにスラッシュ", host: "example.com/x", wantErr: true},
		{name: "ホスト先頭ドット", host: ".example.com", wantErr: true},
		{name: "ホストに ..", host: "example..com", wantErr: true},
		{name: "ポートが数値でない", host: "example.com", port: "abc", wantErr: true},
		{name: "ポート 0", host: "example.com", port: "0", wantErr: true},
		{name: "ポート上限超過", host: "example.com", port: "65536", wantErr: true},
		{name: "ポート負数", host: "example.com", port: "-1", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeHostPort(tc.host, tc.port, tc.defPort, tc.rule)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("normalizeHostPort(%q, %q, %q, %v) = %q, want error", tc.host, tc.port, tc.defPort, tc.rule, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalizeHostPort(%q, %q, %q, %v) のエラー = %v", tc.host, tc.port, tc.defPort, tc.rule, err)
			}
			if got != tc.want {
				t.Errorf("normalizeHostPort(%q, %q, %q, %v) = %q, want %q", tc.host, tc.port, tc.defPort, tc.rule, got, tc.want)
			}
		})
	}
}

// TestValidateHostCharacterization は validateHost の現行挙動を固定する。
func TestValidateHostCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name    string
		host    string
		wantErr bool
	}{
		{name: "通常のホスト", host: "github.com"},
		{name: "アンダースコアを含む", host: "example_host"},
		{name: "ハイフンを含む", host: "a-b.example.com"},
		{name: "IPv4", host: "127.0.0.1"},
		{name: "IPv6 ループバック", host: "::1"},
		{name: "IPv6 完全形", host: "2001:db8::1"},
		{name: "空", host: "", wantErr: true},
		{name: "大文字は直接呼ぶと不正", host: "GitHub.com", wantErr: true},
		{name: "先頭ドット", host: ".github.com", wantErr: true},
		{name: "連続ドット", host: "github..com", wantErr: true},
		{name: "スラッシュ", host: "github.com/x", wantErr: true},
		{name: "@", host: "git@github.com", wantErr: true},
		{name: "コロン", host: "github.com:443", wantErr: true},
		{name: "角括弧", host: "[::1]", wantErr: true},
		{name: "空白", host: "git hub.com", wantErr: true},
		{name: "クエリ文字", host: "github.com?", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateHost(tc.host)
			if tc.wantErr && err == nil {
				t.Fatalf("validateHost(%q) = nil, want error", tc.host)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("validateHost(%q) のエラー = %v", tc.host, err)
			}
		})
	}
}

// TestTrimHostBracketsCharacterization は trimHostBrackets の現行挙動を固定する。
func TestTrimHostBracketsCharacterization(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{in: "[::1]", want: "::1"},
		{in: "::1", want: "::1"},
		{in: "[github.com]", want: "github.com"},
		{in: "github.com", want: "github.com"},
		{in: "[::1", want: "[::1"},
		{in: "", want: ""},
	} {
		t.Run(tc.in, func(t *testing.T) {
			if got := trimHostBrackets(tc.in); got != tc.want {
				t.Errorf("trimHostBrackets(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestNormalizePathSegmentsCharacterization は normalizePathSegments の現行挙動を固定する。
func TestNormalizePathSegmentsCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "空", raw: "", want: ""},
		{name: "空白のみ", raw: "   ", want: ""},
		{name: "スラッシュのみ", raw: "/", want: ""},
		{name: "複数スラッシュのみ", raw: "///", want: ""},
		{name: ".git のみ", raw: ".git", want: ""},
		{name: "前後スラッシュと .git を除去", raw: "/org/repo.git/", want: "org/repo"},
		{name: "前後の空白を除去", raw: "  org/repo  ", want: "org/repo"},
		{name: "大文字小文字は保持", raw: "Org/Repo", want: "Org/Repo"},
		{name: "末尾に .git が重なる場合は 1 回だけ除去", raw: "org/repo.git.git", want: "org/repo.git"},
		{name: ".. セグメント", raw: "org/../repo", wantErr: true},
		{name: ". セグメント", raw: "org/./repo", wantErr: true},
		{name: "内部の二重スラッシュ", raw: "org//repo", wantErr: true},
		{name: "バックスラッシュ", raw: "org/repo\\x", wantErr: true},
		{name: "空白を含むセグメント", raw: "org/my repo", wantErr: true},
		{name: "NUL を含むセグメント", raw: "org/\x00repo", wantErr: true},
		{name: "タブを含むセグメント", raw: "org/\trepo", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizePathSegments(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("normalizePathSegments(%q) = %q, want error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalizePathSegments(%q) のエラー = %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("normalizePathSegments(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

// TestNormalizeRepoAndRulePathCharacterization は normalizeRepoPath と
// normalizeRulePath の現行挙動を固定する。
func TestNormalizeRepoAndRulePathCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name     string
		repoRaw  string
		repoWant string
		repoErr  bool
		ruleRaw  string
		ruleWant string
		ruleErr  bool
	}{
		{name: "空", repoRaw: "", repoErr: true, ruleRaw: "", ruleWant: ""},
		{name: "スラッシュのみ", repoRaw: "/", repoErr: true, ruleRaw: "/", ruleWant: ""},
		{name: "前後スラッシュと .git", repoRaw: "/org/repo.git/", repoWant: "org/repo", ruleRaw: "/org/prefix/", ruleWant: "org/prefix"},
		{name: "内部の二重スラッシュ", repoRaw: "org//repo", repoErr: true, ruleRaw: "org//prefix", ruleErr: true},
		{name: ".. セグメント", repoRaw: "org/../repo", repoErr: true, ruleRaw: "org/../prefix", ruleErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotRepo, err := normalizeRepoPath(tc.repoRaw)
			if tc.repoErr {
				if err == nil {
					t.Fatalf("normalizeRepoPath(%q) = %q, want error", tc.repoRaw, gotRepo)
				}
			} else {
				if err != nil {
					t.Fatalf("normalizeRepoPath(%q) のエラー = %v", tc.repoRaw, err)
				}
				if gotRepo != tc.repoWant {
					t.Errorf("normalizeRepoPath(%q) = %q, want %q", tc.repoRaw, gotRepo, tc.repoWant)
				}
			}
			gotRule, err := normalizeRulePath(tc.ruleRaw)
			if tc.ruleErr {
				if err == nil {
					t.Fatalf("normalizeRulePath(%q) = %q, want error", tc.ruleRaw, gotRule)
				}
			} else {
				if err != nil {
					t.Fatalf("normalizeRulePath(%q) のエラー = %v", tc.ruleRaw, err)
				}
				if gotRule != tc.ruleWant {
					t.Errorf("normalizeRulePath(%q) = %q, want %q", tc.ruleRaw, gotRule, tc.ruleWant)
				}
			}
		})
	}
}

// TestCanonicalFilePathCharacterization は canonicalFilePath の現行挙動を固定する。
func TestCanonicalFilePathCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{name: "通常の絶対パス", in: "/quagent-characterization-nonexistent/repo.git", want: "/quagent-characterization-nonexistent/repo.git"},
		{name: ".. と二重スラッシュを整理", in: "/quagent-characterization-nonexistent/a/../b//repo.git", want: "/quagent-characterization-nonexistent/b/repo.git"},
		{name: "末尾スラッシュを除去", in: "/quagent-characterization-nonexistent/allowed/", want: "/quagent-characterization-nonexistent/allowed"},
		{name: "ルート", in: "/", want: "/"},
		{name: "空", in: "", wantErr: true},
		{name: "相対パス", in: "relative/repo.git", wantErr: true},
		{name: "scheme 付き", in: "file:///quagent-characterization-nonexistent/repo.git", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := canonicalFilePath(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("canonicalFilePath(%q) = %q, want error", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("canonicalFilePath(%q) のエラー = %v", tc.in, err)
			}
			if got != tc.want {
				t.Errorf("canonicalFilePath(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestPathWithinCharacterization は pathWithin の現行挙動を固定する。
func TestPathWithinCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    string
		dir  string
		want bool
	}{
		{name: "完全一致", p: "/a", dir: "/a", want: true},
		{name: "子パス", p: "/a/b", dir: "/a", want: true},
		{name: "孫パス", p: "/a/b/c", dir: "/a/b", want: true},
		{name: "接頭辞が同じだけの別ディレクトリ", p: "/ab", dir: "/a", want: false},
		{name: "接頭辞が同じだけの別パス", p: "/a/bc", dir: "/a/b", want: false},
		{name: "親は子に含まれない", p: "/a", dir: "/a/b", want: false},
		{name: "無関係", p: "/a/b", dir: "/x", want: false},
		{name: "ルート配下の絶対パス", p: "/a/b", dir: "/", want: true},
		{name: "ルート自身", p: "/", dir: "/", want: true},
		{name: "ルート配下の相対パスは含まない", p: "a/b", dir: "/", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := pathWithin(tc.p, tc.dir); got != tc.want {
				t.Errorf("pathWithin(%q, %q) = %v, want %v", tc.p, tc.dir, got, tc.want)
			}
		})
	}
}

// TestAllowedCharacterization は Allowed の現行挙動を固定する。
func TestAllowedCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ref   Ref
		rules []Rule
		want  bool
	}{
		{
			name:  "ホストのみの許可は全パスに一致",
			ref:   Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
			rules: []Rule{{Host: "github.com"}},
			want:  true,
		},
		{
			name:  "パス接頭辞が完全一致",
			ref:   Ref{Scheme: "https", HostKey: "github.com", Path: "org/prefix"},
			rules: []Rule{{Host: "github.com", Path: "org/prefix"}},
			want:  true,
		},
		{
			name:  "パス接頭辞の子パスに一致",
			ref:   Ref{Scheme: "https", HostKey: "github.com", Path: "org/prefix/repo"},
			rules: []Rule{{Host: "github.com", Path: "org/prefix"}},
			want:  true,
		},
		{
			name:  "接頭辞が同じだけの別パスに一致しない",
			ref:   Ref{Scheme: "https", HostKey: "github.com", Path: "org/prefixx/repo"},
			rules: []Rule{{Host: "github.com", Path: "org/prefix"}},
			want:  false,
		},
		{
			name:  "パス接頭辞と無関係なパス",
			ref:   Ref{Scheme: "https", HostKey: "github.com", Path: "org/other"},
			rules: []Rule{{Host: "github.com", Path: "org/prefix"}},
			want:  false,
		},
		{
			name:  "ホスト不一致",
			ref:   Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
			rules: []Rule{{Host: "gitlab.com"}},
			want:  false,
		},
		{
			name:  "ポート付きホストとポートなしルールは不一致",
			ref:   Ref{Scheme: "https", HostKey: "github.com:8443", Path: "org/repo"},
			rules: []Rule{{Host: "github.com"}},
			want:  false,
		},
		{
			name:  "ポート付きホストとポート付きルールは一致",
			ref:   Ref{Scheme: "https", HostKey: "github.com:8443", Path: "org/repo"},
			rules: []Rule{{Host: "github.com:8443"}},
			want:  true,
		},
		{
			name:  "https と ssh はホストキーで区別しない",
			ref:   Ref{Scheme: "ssh", HostKey: "github.com", Path: "org/repo"},
			rules: []Rule{{Host: "github.com"}},
			want:  true,
		},
		{
			name:  "file の完全一致",
			ref:   Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed"},
			rules: []Rule{{File: "/quagent-characterization-nonexistent/allowed"}},
			want:  true,
		},
		{
			name:  "file の子パス",
			ref:   Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed/sub/repo.git"},
			rules: []Rule{{File: "/quagent-characterization-nonexistent/allowed"}},
			want:  true,
		},
		{
			name:  "file の接頭辞が同じだけの別パス",
			ref:   Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed2/repo.git"},
			rules: []Rule{{File: "/quagent-characterization-nonexistent/allowed"}},
			want:  false,
		},
		{
			name:  "file の親パスは子ルールに含まれない",
			ref:   Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed"},
			rules: []Rule{{File: "/quagent-characterization-nonexistent/allowed/repo.git"}},
			want:  false,
		},
		{
			name:  "file ルールがルートなら任意の絶対パスに一致",
			ref:   Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/repo.git"},
			rules: []Rule{{File: "/"}},
			want:  true,
		},
		{
			name:  "file 参照はホストルールに一致しない",
			ref:   Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/repo.git"},
			rules: []Rule{{Host: "github.com"}},
			want:  false,
		},
		{
			name:  "ホスト参照は file ルールに一致しない",
			ref:   Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
			rules: []Rule{{File: "/quagent-characterization-nonexistent/allowed"}},
			want:  false,
		},
		{
			name:  "複数ルールの後半に一致",
			ref:   Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
			rules: []Rule{{Host: "gitlab.com"}, {Host: "github.com", Path: "org"}},
			want:  true,
		},
		{
			name:  "ルールが空",
			ref:   Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
			rules: nil,
			want:  false,
		},
		{
			name:  "file ルールの不一致",
			ref:   Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/other/repo.git"},
			rules: []Rule{{File: "/quagent-characterization-nonexistent/allowed"}},
			want:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Allowed(tc.ref, tc.rules); got != tc.want {
				t.Errorf("Allowed(%+v, %+v) = %v, want %v", tc.ref, tc.rules, got, tc.want)
			}
		})
	}
}

// TestRedactURLCharacterization は RedactURL の現行挙動を固定する。
func TestRedactURLCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{name: "資格情報なし https", in: "https://github.com/org/repo.git", want: "https://github.com/org/repo.git"},
		{name: "https userinfo 除去", in: "https://user:secret@github.com/org/repo.git", want: "https://github.com/org/repo.git"},
		{name: "https ユーザー名のみ除去", in: "https://token@github.com/org/repo.git", want: "https://github.com/org/repo.git"},
		{name: "ssh ユーザー名除去", in: "ssh://git@github.com/org/repo.git", want: "ssh://github.com/org/repo.git"},
		{name: "ssh パスワード除去", in: "ssh://git:secret@github.com/org/repo.git", want: "ssh://github.com/org/repo.git"},
		{name: "ssh 空ユーザー除去", in: "ssh://@github.com/org/repo.git", want: "ssh://github.com/org/repo.git"},
		{name: "パスの @ は残す", in: "https://user:secret@github.com/org/repo@2.git", want: "https://github.com/org/repo@2.git"},
		{name: "https query 除去", in: "https://github.com/org/repo.git?token=secret", want: "https://github.com/org/repo.git"},
		{name: "https fragment 除去", in: "https://github.com/org/repo.git#frag", want: "https://github.com/org/repo.git"},
		{name: "https query と fragment 除去", in: "https://github.com/org/repo.git?token=secret#frag", want: "https://github.com/org/repo.git"},
		{name: "https userinfo と query と fragment 除去", in: "https://user:secret@github.com/org/repo.git?token=secret#frag", want: "https://github.com/org/repo.git"},
		{name: "https 末尾 ? 除去", in: "https://github.com/org/repo.git?", want: "https://github.com/org/repo.git"},
		{name: "前後の空白を除去", in: "  https://user:secret@github.com/org/repo.git?x=1  ", want: "https://github.com/org/repo.git"},
		{name: "scp ユーザー付きはそのまま", in: "git@github.com:org/repo.git", want: "git@github.com:org/repo.git"},
		{name: "scp user:pass@ 除去", in: "git:secret@github.com:org/repo.git", want: "github.com:org/repo.git"},
		{name: "scp user:pass@ と query 除去", in: "git:secret@github.com:org/repo.git?token=secret", want: "github.com:org/repo.git"},
		{name: "scp ユーザー付きと query 除去", in: "git@github.com:org/repo.git?token=secret", want: "git@github.com:org/repo.git"},
		{name: "scp ユーザー付きと fragment 除去", in: "git@github.com:org/repo.git#frag", want: "git@github.com:org/repo.git"},
		{name: "scp user:pass@ と fragment 除去", in: "git:secret@github.com:org/repo.git#frag", want: "github.com:org/repo.git"},
		{name: "scp ユーザーなし", in: "github.com:org/repo", want: "github.com:org/repo"},
		{name: "ローカルパスはそのまま", in: "/home/someone/repos/quagent", want: "/home/someone/repos/quagent"},
		{name: "空", in: "", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactURL(tc.in); got != tc.want {
				t.Errorf("RedactURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestStripURLCredentialsCharacterization は StripURLCredentials の現行挙動を固定する。
func TestStripURLCredentialsCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{name: "空", in: "", want: ""},
		{name: "資格情報なし https", in: "https://github.com/org/repo.git", want: "https://github.com/org/repo.git"},
		{name: "https user:pass 除去", in: "https://user:secret@github.com/org/repo.git", want: "https://github.com/org/repo.git"},
		{name: "https ユーザー名のみ除去", in: "https://user@github.com/org/repo.git", want: "https://github.com/org/repo.git"},
		{name: "ssh git@ 除去", in: "ssh://git@github.com/org/repo.git", want: "ssh://github.com/org/repo.git"},
		{name: "パスの @ は残す", in: "https://user:secret@github.com/org/repo@2.git", want: "https://github.com/org/repo@2.git"},
		{name: "query の @ は残す", in: "https://github.com/org/repo.git?x=a@b", want: "https://github.com/org/repo.git?x=a@b"},
		{name: "authority に複数 @ があれば最後を境界にする", in: "https://a@b@github.com/org/repo.git", want: "https://github.com/org/repo.git"},
		{name: "scp 形式はそのまま", in: "git@github.com:org/repo.git", want: "git@github.com:org/repo.git"},
		{name: "scp 形式の user:pass@ もそのまま", in: "git:secret@github.com:org/repo.git", want: "git:secret@github.com:org/repo.git"},
		{name: "ローカルパスはそのまま", in: "/home/someone/repos/quagent", want: "/home/someone/repos/quagent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := StripURLCredentials(tc.in); got != tc.want {
				t.Errorf("StripURLCredentials(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestValidateBranchCharacterization は ValidateBranch の現行挙動を固定する。
func TestValidateBranchCharacterization(t *testing.T) {
	longValid := strings.Repeat("a", 255)
	longInvalid := strings.Repeat("a", 256)
	for _, tc := range []struct {
		name    string
		in      string
		wantErr bool
	}{
		{name: "main", in: "main"},
		{name: "develop", in: "develop"},
		{name: "スラッシュ区切り", in: "feature/foo-bar"},
		{name: "バージョン形式", in: "release-1.2.3"},
		{name: "アンダースコア", in: "user_name/branch"},
		{name: "英数字と記号の組み合わせ", in: "A-Z_0.9/a/b"},
		{name: "ドット始まりのセグメントは先頭でなければ通る", in: "feature/.hidden"},
		{name: "拡張子 .lock を含むが末尾でない", in: "foo.lock/bar"},
		{name: "長さ 255 は上限ちょうど", in: longValid},
		{name: "空", in: "", wantErr: true},
		{name: "先頭が -", in: "-main", wantErr: true},
		{name: "選択肢風の名前", in: "--upload-pack=evil", wantErr: true},
		{name: "先頭が .", in: ".hidden", wantErr: true},
		{name: "先頭が /", in: "/main", wantErr: true},
		{name: "末尾が /", in: "main/", wantErr: true},
		{name: "末尾が .lock", in: "main.lock", wantErr: true},
		{name: "セグメント末尾が .lock", in: "feature/foo.lock", wantErr: true},
		{name: ".. を含む", in: "foo..bar", wantErr: true},
		{name: "// を含む", in: "feature//foo", wantErr: true},
		{name: "@{ を含む", in: "foo@{1}", wantErr: true},
		{name: "空白を含む", in: "main branch", wantErr: true},
		{name: "~ を含む", in: "main~1", wantErr: true},
		{name: "^ を含む", in: "main^", wantErr: true},
		{name: "コロンを含む", in: "main:foo", wantErr: true},
		{name: "バックスラッシュを含む", in: "main\\foo", wantErr: true},
		{name: "@ を含む", in: "foo@bar", wantErr: true},
		{name: "非 ASCII", in: "ブランチ", wantErr: true},
		{name: "NUL を含む", in: "main\x00", wantErr: true},
		{name: "DEL を含む", in: "main\x7f", wantErr: true},
		{name: "改行を含む", in: "main\n", wantErr: true},
		{name: "長さ 256 は上限超過", in: longInvalid, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateBranch(tc.in)
			if tc.wantErr && err == nil {
				t.Fatalf("ValidateBranch(%q) = nil, want error", tc.in)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("ValidateBranch(%q) のエラー = %v", tc.in, err)
			}
		})
	}
}
