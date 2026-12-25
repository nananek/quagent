package sandbox

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
)

// ProtectedPathsConfigPath は opencode のツールフィルターへ渡す保護パス定義。
// root 所有 0644 で置き、opencode 本体だけが読む。
const ProtectedPathsConfigPath = "/etc/quagent/protected-paths.json"

// ProtectedPathsVersion は JSON の形式バージョン。
const ProtectedPathsVersion = 1

// ProtectedPathRule は保護パスを、ホーム配下または環境変数基準の規則として表す。
// 値は subbox の機密マスクと同じ規則を使い、opencode 側は実行時の環境変数で解く。
type ProtectedPathRule struct {
	Base     string `json:"base"` // "home" または "env"
	Var      string `json:"var,omitempty"`
	Fallback string `json:"fallback,omitempty"`
	Rel      string `json:"rel,omitempty"`
	Suffix   string `json:"suffix,omitempty"`
	Dir      bool   `json:"dir,omitempty"`
}

// ProtectedPathsSpec は opencode ツールフィルターへ渡す単一のパス定義。
type ProtectedPathsSpec struct {
	Version       int                 `json:"version"`
	Home          string              `json:"home"`
	Rules         []ProtectedPathRule `json:"rules"`
	WriteRoots    []string            `json:"write_roots"`
	ProcSensitive []string            `json:"proc_sensitive"`
}

// baseSensitivePathRules は subbox が不可視化するパスと同義の規則。
func baseSensitivePathRules() []ProtectedPathRule {
	rules := make([]ProtectedPathRule, 0, len(sensitiveAgentConfigDirs)+14)
	for _, rel := range sensitiveAgentConfigDirs {
		rules = append(rules, ProtectedPathRule{Base: "home", Rel: rel, Dir: true})
	}
	rules = append(rules, ProtectedPathRule{Base: "home", Rel: ".claude.json"})
	// remote login の CLI トークン。remote login の SSH シェルは __sandbox なので
	// ここで不可視化しても読めるが、エージェントの子プロセス (subbox) には見せない。
	rules = append(rules, ProtectedPathRule{Base: "home", Rel: ".quagent/remote-token"})
	for _, x := range []struct {
		name     string
		fallback string
	}{
		{"XDG_CONFIG_HOME", ".config"},
		{"XDG_STATE_HOME", ".local/state"},
		{"XDG_DATA_HOME", ".local/share"},
		{"XDG_CACHE_HOME", ".cache"},
	} {
		rules = append(rules, ProtectedPathRule{Base: "env", Var: x.name, Fallback: x.fallback, Rel: "opencode", Dir: true})
	}
	rules = append(rules,
		ProtectedPathRule{Base: "env", Var: "OPENCODE_CONFIG_DIR", Dir: true},
		ProtectedPathRule{Base: "env", Var: "OPENCODE_CONFIG"},
		ProtectedPathRule{Base: "env", Var: "OPENCODE_DB"},
		ProtectedPathRule{Base: "env", Var: "OPENCODE_DB", Suffix: "-wal"},
		ProtectedPathRule{Base: "env", Var: "OPENCODE_DB", Suffix: "-shm"},
	)
	return rules
}

// toolOnlyProtectedPathRules は subbox のマスクには含めず、opencode の read/edit 系
// ツールにだけ追加で隠すパス。署名用の .ssh は subbox からは読める必要がある。
func toolOnlyProtectedPathRules() []ProtectedPathRule {
	return []ProtectedPathRule{
		{Base: "home", Rel: ".ssh", Dir: true},
	}
}

// ProtectedPathsSpecFor は opencode ツールフィルター用の定義を返す。
func ProtectedPathsSpecFor(home string) ProtectedPathsSpec {
	rules := append(baseSensitivePathRules(), toolOnlyProtectedPathRules()...)
	return ProtectedPathsSpec{
		Version:       ProtectedPathsVersion,
		Home:          home,
		Rules:         rules,
		WriteRoots:    []string{"/work", "/tmp", "/var/tmp", "/dev/shm"},
		ProcSensitive: []string{"environ", "mem", "fd", "root"},
	}
}

// JSON は ProtectedPathsSpec を JSON にする。
func (s ProtectedPathsSpec) JSON() ([]byte, error) {
	return json.MarshalIndent(s, "", "  ")
}

// expandProtectedPathRules は規則を環境変数で展開する。subbox のマスクと同じ
// 展開規則にそろえる (XDG の相対値はホーム基準、OPENCODE_* は相対なら cwd 基準)。
func expandProtectedPathRules(home string, env []string, rules []ProtectedPathRule) []maskTarget {
	e := envMap(env)
	out := make([]maskTarget, 0, len(rules))
	for _, r := range rules {
		var base string
		switch r.Base {
		case "home":
			base = home
		case "env":
			v := e[r.Var]
			if v == "" {
				if r.Fallback == "" {
					continue
				}
				base = filepath.Join(home, r.Fallback)
				break
			}
			if filepath.IsAbs(v) {
				base = v
				break
			}
			switch r.Var {
			case "OPENCODE_CONFIG_DIR", "OPENCODE_CONFIG", "OPENCODE_DB":
				if abs, err := filepath.Abs(v); err == nil {
					base = abs
				} else {
					base = filepath.Join(home, v)
				}
			default:
				base = filepath.Join(home, strings.TrimPrefix(v, "/"))
			}
		default:
			continue
		}
		p := base
		if r.Rel != "" {
			p = filepath.Join(base, r.Rel)
		}
		if r.Suffix != "" {
			p += r.Suffix
		}
		out = append(out, maskTarget{Path: filepath.Clean(p), Dir: r.Dir})
	}
	return dedupeMaskTargets(out)
}

// ExpandProtectedPaths は ProtectedPathsSpec を環境変数で絶対パス集合へ展開する。
// opencode 側プラグインと同じ規則で解けることをテストするために公開する。
func ExpandProtectedPaths(spec ProtectedPathsSpec, env []string) ([]string, error) {
	if spec.Home == "" {
		return nil, fmt.Errorf("protected-paths: home が空")
	}
	targets := expandProtectedPathRules(spec.Home, env, spec.Rules)
	out := make([]string, 0, len(targets))
	for _, t := range targets {
		if t.Path != "" {
			out = append(out, t.Path)
		}
	}
	return out, nil
}
