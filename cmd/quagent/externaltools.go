package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/exttool"
	"github.com/nananek/quagent/internal/mcpproxy"
	"github.com/nananek/quagent/internal/toolserver"
)

// resolveToolSelection はセッションへ渡す外部ツールサーバー名を決める。
// explicitSet なら explicit がそのまま選択 (空なら 1 つも渡さない)。
// そうでなければ設定の enabled を既定とし、with / without で足し引きする。
// 設定に無い名前はタイプミスとしてエラーにする。
func resolveToolSelection(cfg *config.Config, explicit []string, explicitSet bool, with, without []string) ([]string, error) {
	tools, err := cfg.ExternalTools()
	if err != nil {
		return nil, err
	}
	known := map[string]config.ExternalTool{}
	for _, tool := range tools {
		known[tool.Name] = tool
	}
	check := func(names []string) error {
		for _, name := range names {
			if _, ok := known[name]; !ok {
				var available []string
				for _, tool := range tools {
					available = append(available, tool.Name)
				}
				if len(available) == 0 {
					return fmt.Errorf("外部ツール %q は設定に無い (tool_servers / mcp_servers が未設定)", name)
				}
				return fmt.Errorf("外部ツール %q は設定に無い (使えるもの: %s)", name, strings.Join(available, ", "))
			}
		}
		return nil
	}
	if err := check(explicit); err != nil {
		return nil, err
	}
	if err := check(with); err != nil {
		return nil, err
	}
	if err := check(without); err != nil {
		return nil, err
	}

	selected := map[string]bool{}
	if explicitSet {
		for _, name := range explicit {
			selected[name] = true
		}
	} else {
		for _, tool := range tools {
			if tool.Enabled {
				selected[tool.Name] = true
			}
		}
		for _, name := range with {
			selected[name] = true
		}
		for _, name := range without {
			delete(selected, name)
		}
	}
	out := make([]string, 0, len(selected))
	for name := range selected {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// loadExternalTools は選択されたサーバーへ host から接続し、ツールを集める。
// 到達できない・読めないサーバーは警告を出して飛ばす (他のサーバーや
// run そのものは止めない)。
func loadExternalTools(cfg *config.Config, selection []string, consoleLog func(string)) *exttool.Set {
	userAgent := ""
	if cfg.HeaderPolicy != nil && cfg.HeaderPolicy.Enabled {
		userAgent = cfg.HeaderPolicy.FixedUserAgent()
		toolserver.UserAgent = userAgent
	}

	type loaded struct {
		tools  []exttool.Tool
		closer interface{ Close() error }
	}
	results := make([]*loaded, len(selection))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, name := range selection {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if srvCfg, ok := cfg.ToolServers[name]; ok {
				srv, err := toolserver.Load(ctx, name, srvCfg, consoleLog)
				if err != nil {
					logf("警告: ツールサーバーを使えない (飛ばす): %s", exttool.SanitizeLogText(err.Error()))
					return
				}
				transport := "HTTP"
				if srvCfg.UsesSocket() {
					transport = "Unix socket"
				}
				auth := "認証なし"
				if srvCfg.NeedsAuth() {
					auth = "認証あり"
				}
				logf("外部ツール %s (OpenAPI %s, %s): %d 個のツールを渡す: %s",
					name, transport, auth, len(srv.ToolNames()), strings.Join(srv.ToolNames(), ", "))
				results[i] = &loaded{tools: srv.Tools()}
				return
			}
			if srvCfg, ok := cfg.MCPServers[name]; ok {
				srv, err := mcpproxy.Load(ctx, name, srvCfg, consoleLog, userAgent)
				if err != nil {
					logf("警告: MCP サーバーを使えない (飛ばす): %s", exttool.SanitizeLogText(err.Error()))
					return
				}
				transport := "HTTP"
				if srvCfg.UsesSocket() {
					transport = "Unix socket"
				} else if len(srvCfg.Command) > 0 {
					transport = "stdio"
				}
				auth := "認証なし"
				if srvCfg.NeedsAuth() {
					auth = "認証あり"
				}
				logf("外部ツール %s (MCP %s, %s): %d 個のツールを渡す: %s",
					name, transport, auth, len(srv.ToolNames()), strings.Join(srv.ToolNames(), ", "))
				results[i] = &loaded{tools: srv.Tools(), closer: srv}
			}
		}()
	}
	wg.Wait()

	set := &exttool.Set{}
	for _, res := range results {
		if res == nil {
			continue
		}
		set.Tools = append(set.Tools, res.tools...)
		if res.closer != nil {
			set.Closers = append(set.Closers, res.closer)
		}
	}
	return set
}

// applyToolSelection は選択されたサーバーを読み込み、レジストリへ差し替える。
func applyToolSelection(registry *exttool.Registry, cfg *config.Config, selection []string, consoleLog func(string)) error {
	set := loadExternalTools(cfg, selection, consoleLog)
	if err := registry.Replace(set); err != nil {
		_ = set.Close()
		return err
	}
	return nil
}
