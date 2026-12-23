package main

import (
	"strings"
	"testing"

	"github.com/nananek/quagent/internal/remoterepo"
)

// TestParseRemoteRepoURLCharacterization は ParseURL の現行挙動を固定する。
func TestParseRemoteRepoURLCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		want    remoterepo.Ref
		wantErr bool
	}{
		{
			name: "https 正常形",
			raw:  "https://github.com/org/repo.git",
			want: remoterepo.Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "https 大文字 scheme・ホスト・既定ポート・末尾スラッシュ",
			raw:  "HTTPS://GitHub.COM:443/Org/Repo.git/",
			want: remoterepo.Ref{Scheme: "https", HostKey: "github.com", Path: "Org/Repo"},
		},
		{
			name: "https 非既定ポート",
			raw:  "https://gitea.example.com:8443/org/repo",
			want: remoterepo.Ref{Scheme: "https", HostKey: "gitea.example.com:8443", Path: "org/repo"},
		},
		{
			name: "https ホスト末尾ドット",
			raw:  "https://github.com./org/repo",
			want: remoterepo.Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "https IPv6 既定ポート省略と小文字化",
			raw:  "https://[2001:DB8::1]:443/org/repo.git",
			want: remoterepo.Ref{Scheme: "https", HostKey: "[2001:db8::1]", Path: "org/repo"},
		},
		{
			name: "https IPv6 非既定ポート",
			raw:  "https://[2001:db8::1]:8443/org/repo",
			want: remoterepo.Ref{Scheme: "https", HostKey: "[2001:db8::1]:8443", Path: "org/repo"},
		},
		{
			name: "https ホスト直後の二重スラッシュは先頭を落とす",
			raw:  "https://github.com//org/repo",
			want: remoterepo.Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "https 末尾スラッシュ",
			raw:  "https://github.com/org/repo/",
			want: remoterepo.Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name:    "https ForceQuery 末尾 ? は拒否",
			raw:     "https://github.com/org/repo?",
			wantErr: true,
		},
		{
			name: "ssh 正常形",
			raw:  "ssh://git@github.com/org/repo.git",
			want: remoterepo.Ref{Scheme: "ssh", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "ssh 既定ポート省略",
			raw:  "ssh://git@github.com:22/org/repo.git",
			want: remoterepo.Ref{Scheme: "ssh", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "ssh 非既定ポート",
			raw:  "ssh://git@gitea.example.com:2222/org/repo",
			want: remoterepo.Ref{Scheme: "ssh", HostKey: "gitea.example.com:2222", Path: "org/repo"},
		},
		{
			name: "ssh ユーザーなし",
			raw:  "ssh://github.com/org/repo",
			want: remoterepo.Ref{Scheme: "ssh", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "ssh IPv6 既定ポート省略",
			raw:  "ssh://git@[2001:DB8::1]:22/org/repo",
			want: remoterepo.Ref{Scheme: "ssh", HostKey: "[2001:db8::1]", Path: "org/repo"},
		},
		{
			name: "scp 正常形",
			raw:  "git@github.com:org/repo.git",
			want: remoterepo.Ref{Scheme: "ssh", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name: "scp 大文字ホストと末尾ドット",
			raw:  "git@GitHub.COM.:org/repo",
			want: remoterepo.Ref{Scheme: "ssh", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name:    "scp IPv6 角括弧は最初のコロンで区切られて拒否",
			raw:     "git@[2001:DB8::1]:org/repo",
			wantErr: true,
		},
		{
			name: "scp パス先頭スラッシュ",
			raw:  "git@github.com:/org/repo",
			want: remoterepo.Ref{Scheme: "ssh", HostKey: "github.com", Path: "org/repo"},
		},
		{
			name:    "scp user 無しは拒否",
			raw:     "github.com:owner/repo",
			wantErr: true,
		},
		{
			name: "file 絶対パス",
			raw:  "file:///quagent-characterization-nonexistent/allowed/repo.git",
			want: remoterepo.Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed/repo.git"},
		},
		{
			name: "file localhost",
			raw:  "file://localhost/quagent-characterization-nonexistent/allowed/repo.git",
			want: remoterepo.Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed/repo.git"},
		},
		{
			name: "file 大文字 LOCALHOST",
			raw:  "file://LOCALHOST/quagent-characterization-nonexistent/allowed/repo.git",
			want: remoterepo.Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed/repo.git"},
		},
		{
			name: "file パス .. を正規化",
			raw:  "file:///quagent-characterization-nonexistent/a/../b/repo.git",
			want: remoterepo.Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/b/repo.git"},
		},
		{
			name: "file パス二重スラッシュを正規化",
			raw:  "file:///quagent-characterization-nonexistent//allowed/repo.git",
			want: remoterepo.Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed/repo.git"},
		},
		{
			name:    "file ForceQuery 末尾 ? は拒否",
			raw:     "file:///quagent-characterization-nonexistent/repo?",
			wantErr: true,
		},
		{
			name: "前後の空白を除去",
			raw:  "  https://github.com/org/repo.git  ",
			want: remoterepo.Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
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
			got, err := remoterepo.ParseURL(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("remoterepo.ParseURL(%q) = %+v, want error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("remoterepo.ParseURL(%q) のエラー = %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("remoterepo.ParseURL(%q) = %+v, want %+v", tc.raw, got, tc.want)
			}
		})
	}
}

// TestParseRemoteRepoRuleCharacterization は ParseRule の現行挙動を固定する。
func TestParseRemoteRepoRuleCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entry   string
		want    remoterepo.Rule
		wantErr bool
	}{
		{
			name:  "ホストのみ",
			entry: "github.com",
			want:  remoterepo.Rule{Host: "github.com"},
		},
		{
			name:  "前後空白・大文字・末尾ドット",
			entry: "  GitHub.COM.  ",
			want:  remoterepo.Rule{Host: "github.com"},
		},
		{
			name:  "既定ポート 443 を省略",
			entry: "github.com:443",
			want:  remoterepo.Rule{Host: "github.com"},
		},
		{
			name:  "既定ポート 22 を省略",
			entry: "github.com:22",
			want:  remoterepo.Rule{Host: "github.com"},
		},
		{
			name:  "既定ポート 80 を省略",
			entry: "github.com:80",
			want:  remoterepo.Rule{Host: "github.com"},
		},
		{
			name:  "非既定ポート",
			entry: "github.com:8443",
			want:  remoterepo.Rule{Host: "github.com:8443"},
		},
		{
			name:  "ホストとパス接頭辞",
			entry: "github.com/org/prefix",
			want:  remoterepo.Rule{Host: "github.com", Path: "org/prefix"},
		},
		{
			name:  "パスの大文字と .git と末尾スラッシュ",
			entry: "example.com/Org/Repo.git/",
			want:  remoterepo.Rule{Host: "example.com", Path: "Org/Repo"},
		},
		{
			name:  "ホスト直後の二重スラッシュ",
			entry: "example.com//org",
			want:  remoterepo.Rule{Host: "example.com", Path: "org"},
		},
		{
			name:  "ホスト末尾スラッシュ",
			entry: "github.com/",
			want:  remoterepo.Rule{Host: "github.com"},
		},
		{
			name:  "scheme 接頭辞 https",
			entry: "https://github.com/org/prefix",
			want:  remoterepo.Rule{Host: "github.com", Path: "org/prefix"},
		},
		{
			name:  "scheme 接頭辞 https 非既定ポート",
			entry: "https://github.com:8443/org/prefix",
			want:  remoterepo.Rule{Host: "github.com:8443", Path: "org/prefix"},
		},
		{
			name:  "scheme 接頭辞 https 既定ポート",
			entry: "https://github.com:443/org",
			want:  remoterepo.Rule{Host: "github.com", Path: "org"},
		},
		{
			name:  "scheme 接頭辞 ssh",
			entry: "ssh://github.com/org/prefix",
			want:  remoterepo.Rule{Host: "github.com", Path: "org/prefix"},
		},
		{
			name:  "scheme 大文字とホスト大文字",
			entry: "HTTPS://GitHub.COM/Org",
			want:  remoterepo.Rule{Host: "github.com", Path: "Org"},
		},
		{
			name:    "ForceQuery 末尾 ? 付き https は拒否",
			entry:   "https://github.com/org?",
			wantErr: true,
		},
		{
			name:    "ForceQuery 末尾 ? 付き ホストのみは拒否",
			entry:   "https://github.com/?",
			wantErr: true,
		},
		{
			name:  "IPv6 角括弧",
			entry: "[2001:DB8::1]",
			want:  remoterepo.Rule{Host: "[2001:db8::1]"},
		},
		{
			name:  "IPv6 角括弧と非既定ポート",
			entry: "[2001:db8::1]:8443",
			want:  remoterepo.Rule{Host: "[2001:db8::1]:8443"},
		},
		{
			name:  "IPv6 角括弧と既定ポート",
			entry: "[2001:db8::1]:22",
			want:  remoterepo.Rule{Host: "[2001:db8::1]"},
		},
		{
			name:  "IPv6 角括弧なし",
			entry: "2001:db8::1",
			want:  remoterepo.Rule{Host: "[2001:db8::1]"},
		},
		{
			name:  "scheme 付き IPv6",
			entry: "https://[2001:DB8::1]/org",
			want:  remoterepo.Rule{Host: "[2001:db8::1]", Path: "org"},
		},
		{
			name:  "file 絶対パス",
			entry: "file:///quagent-characterization-nonexistent/allowed",
			want:  remoterepo.Rule{File: "/quagent-characterization-nonexistent/allowed"},
		},
		{
			name:  "file localhost",
			entry: "file://localhost/quagent-characterization-nonexistent/allowed",
			want:  remoterepo.Rule{File: "/quagent-characterization-nonexistent/allowed"},
		},
		{
			name:  "file 大文字 LOCALHOST",
			entry: "file://LOCALHOST/quagent-characterization-nonexistent/allowed",
			want:  remoterepo.Rule{File: "/quagent-characterization-nonexistent/allowed"},
		},
		{
			name:  "file パス .. を正規化",
			entry: "file:///quagent-characterization-nonexistent/a/../allowed",
			want:  remoterepo.Rule{File: "/quagent-characterization-nonexistent/allowed"},
		},
		{
			name:  "file パス二重スラッシュを正規化",
			entry: "file:///quagent-characterization-nonexistent//allowed",
			want:  remoterepo.Rule{File: "/quagent-characterization-nonexistent/allowed"},
		},
		{
			name:  "file 末尾スラッシュを正規化",
			entry: "file:///quagent-characterization-nonexistent/allowed/",
			want:  remoterepo.Rule{File: "/quagent-characterization-nonexistent/allowed"},
		},
		{
			name:  "file ルート",
			entry: "file:///",
			want:  remoterepo.Rule{File: "/"},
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
			got, err := remoterepo.ParseRule(tc.entry)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("remoterepo.ParseRule(%q) = %+v, want error", tc.entry, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("remoterepo.ParseRule(%q) のエラー = %v", tc.entry, err)
			}
			if got != tc.want {
				t.Errorf("remoterepo.ParseRule(%q) = %+v, want %+v", tc.entry, got, tc.want)
			}
		})
	}
}

// TestRemoteRepoAllowedCharacterization は Allowed の現行挙動を固定する。
func TestRemoteRepoAllowedCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ref   remoterepo.Ref
		rules []remoterepo.Rule
		want  bool
	}{
		{
			name:  "ホストのみの許可は全パスに一致",
			ref:   remoterepo.Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
			rules: []remoterepo.Rule{{Host: "github.com"}},
			want:  true,
		},
		{
			name:  "パス接頭辞が完全一致",
			ref:   remoterepo.Ref{Scheme: "https", HostKey: "github.com", Path: "org/prefix"},
			rules: []remoterepo.Rule{{Host: "github.com", Path: "org/prefix"}},
			want:  true,
		},
		{
			name:  "パス接頭辞の子パスに一致",
			ref:   remoterepo.Ref{Scheme: "https", HostKey: "github.com", Path: "org/prefix/repo"},
			rules: []remoterepo.Rule{{Host: "github.com", Path: "org/prefix"}},
			want:  true,
		},
		{
			name:  "接頭辞が同じだけの別パスに一致しない",
			ref:   remoterepo.Ref{Scheme: "https", HostKey: "github.com", Path: "org/prefixx/repo"},
			rules: []remoterepo.Rule{{Host: "github.com", Path: "org/prefix"}},
			want:  false,
		},
		{
			name:  "パス接頭辞と無関係なパス",
			ref:   remoterepo.Ref{Scheme: "https", HostKey: "github.com", Path: "org/other"},
			rules: []remoterepo.Rule{{Host: "github.com", Path: "org/prefix"}},
			want:  false,
		},
		{
			name:  "ホスト不一致",
			ref:   remoterepo.Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
			rules: []remoterepo.Rule{{Host: "gitlab.com"}},
			want:  false,
		},
		{
			name:  "ポート付きホストとポートなしルールは不一致",
			ref:   remoterepo.Ref{Scheme: "https", HostKey: "github.com:8443", Path: "org/repo"},
			rules: []remoterepo.Rule{{Host: "github.com"}},
			want:  false,
		},
		{
			name:  "ポート付きホストとポート付きルールは一致",
			ref:   remoterepo.Ref{Scheme: "https", HostKey: "github.com:8443", Path: "org/repo"},
			rules: []remoterepo.Rule{{Host: "github.com:8443"}},
			want:  true,
		},
		{
			name:  "https と ssh はホストキーで区別しない",
			ref:   remoterepo.Ref{Scheme: "ssh", HostKey: "github.com", Path: "org/repo"},
			rules: []remoterepo.Rule{{Host: "github.com"}},
			want:  true,
		},
		{
			name:  "file の完全一致",
			ref:   remoterepo.Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed"},
			rules: []remoterepo.Rule{{File: "/quagent-characterization-nonexistent/allowed"}},
			want:  true,
		},
		{
			name:  "file の子パス",
			ref:   remoterepo.Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed/sub/repo.git"},
			rules: []remoterepo.Rule{{File: "/quagent-characterization-nonexistent/allowed"}},
			want:  true,
		},
		{
			name:  "file の接頭辞が同じだけの別パス",
			ref:   remoterepo.Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed2/repo.git"},
			rules: []remoterepo.Rule{{File: "/quagent-characterization-nonexistent/allowed"}},
			want:  false,
		},
		{
			name:  "file の親パスは子ルールに含まれない",
			ref:   remoterepo.Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/allowed"},
			rules: []remoterepo.Rule{{File: "/quagent-characterization-nonexistent/allowed/repo.git"}},
			want:  false,
		},
		{
			name:  "file ルールがルートなら任意の絶対パスに一致",
			ref:   remoterepo.Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/repo.git"},
			rules: []remoterepo.Rule{{File: "/"}},
			want:  true,
		},
		{
			name:  "file 参照はホストルールに一致しない",
			ref:   remoterepo.Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/repo.git"},
			rules: []remoterepo.Rule{{Host: "github.com"}},
			want:  false,
		},
		{
			name:  "ホスト参照は file ルールに一致しない",
			ref:   remoterepo.Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
			rules: []remoterepo.Rule{{File: "/quagent-characterization-nonexistent/allowed"}},
			want:  false,
		},
		{
			name:  "複数ルールの後半に一致",
			ref:   remoterepo.Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
			rules: []remoterepo.Rule{{Host: "gitlab.com"}, {Host: "github.com", Path: "org"}},
			want:  true,
		},
		{
			name:  "ルールが空",
			ref:   remoterepo.Ref{Scheme: "https", HostKey: "github.com", Path: "org/repo"},
			rules: nil,
			want:  false,
		},
		{
			name:  "file ルールの不一致",
			ref:   remoterepo.Ref{Scheme: "file", FilePath: "/quagent-characterization-nonexistent/other/repo.git"},
			rules: []remoterepo.Rule{{File: "/quagent-characterization-nonexistent/allowed"}},
			want:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := remoterepo.Allowed(tc.ref, tc.rules); got != tc.want {
				t.Errorf("remoterepo.Allowed(%+v, %+v) = %v, want %v", tc.ref, tc.rules, got, tc.want)
			}
		})
	}
}

// TestRedactRemoteURLCharacterization は RedactURL の現行挙動を固定する。
func TestRedactRemoteURLCharacterization(t *testing.T) {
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
			if got := remoterepo.RedactURL(tc.in); got != tc.want {
				t.Errorf("remoterepo.RedactURL(%q) = %q, want %q", tc.in, got, tc.want)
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
			if got := remoterepo.StripURLCredentials(tc.in); got != tc.want {
				t.Errorf("remoterepo.StripURLCredentials(%q) = %q, want %q", tc.in, got, tc.want)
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
			err := remoterepo.ValidateBranch(tc.in)
			if tc.wantErr && err == nil {
				t.Fatalf("remoterepo.ValidateBranch(%q) = nil, want error", tc.in)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("remoterepo.ValidateBranch(%q) のエラー = %v", tc.in, err)
			}
		})
	}
}
