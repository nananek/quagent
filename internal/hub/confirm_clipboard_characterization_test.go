package hub

import (
	"regexp"
	"strings"
	"testing"
)

// このファイルのテストは DRY 項目 17 の共通化後の挙動を固定する。
// 確認ダイアログは hub-ui.js の ui.confirm()、クリップボードは
// ui.wireCopyButton() に集約され、各画面は共通部品を使う。

func assertJSContains(t *testing.T, label, src string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(src, part) {
			t.Errorf("%s に必要な記述 %q が無い", label, part)
		}
	}
}

func assertJSAbsent(t *testing.T, label, src string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if strings.Contains(src, part) {
			t.Errorf("%s に現行では無い記述 %q がある", label, part)
		}
	}
}

func extractHTMLDialog(t *testing.T, src, id string) string {
	t.Helper()
	re := regexp.MustCompile(`(?s)<dialog id="` + regexp.QuoteMeta(id) + `"[^>]*>.*?</dialog>`)
	block := re.FindString(src)
	if block == "" {
		t.Fatalf("HTML に <dialog id=%q> が無い", id)
	}
	return block
}

// TestTerminateDialogCharacterization はセッション終了と共通 ui.confirm() の挙動を固定する。
func TestTerminateDialogCharacterization(t *testing.T) {
	appJS := readAsset(t, "assets/app.js")
	hubUI := readAsset(t, "assets/hub-ui.js")
	runTerminate := extractJSFunction(t, appJS, "runTerminate")
	openConfirm := extractJSFunction(t, hubUI, "confirmDialog")
	fallback := extractJSFunction(t, hubUI, "confirmFallback")
	runAction := extractJSFunction(t, hubUI, "runConfirmAction")
	cancel := extractJSFunction(t, hubUI, "cancelConfirm")
	ensure := extractJSFunction(t, hubUI, "ensureConfirmDialog")

	t.Run("appの終了処理はui_confirmを使う", func(t *testing.T) {
		assertJSAbsent(t, "app.js", appJS, "function getTerminateDialog")
		assertJSContains(t, "runTerminate", runTerminate,
			"const result = await ui.confirm({",
			`title: "エージェントを終了しますか？"`,
			`message: "セッション「" + (job.name || job.id) + "」のエージェントを終了します。"`,
			`note: "終了すると VM も停止し、このセッションは登録から外れます。"`,
			`confirmLabel: "終了する"`,
			`cancelLabel: "キャンセル"`,
			"danger: true,",
			`pendingMessage: "終了を要求しています…"`,
			"trigger: job.trigger,",
			"onStart: () => { if (job.onStart) job.onStart(); },",
			"onError: (msg) => { if (job.onError) job.onError(msg); },",
			`fetch("/api/sessions/" + encodeURIComponent(job.id) + "/terminate"`,
			`"エージェントを終了できませんでした (通信エラー)。"`,
			`"エージェントを終了できませんでした (" + res.status + ")"`,
			`if (result.status === "confirmed" && job.onSuccess) {`,
			"job.onSuccess(result.value, job.id);",
		)
		assertJSAbsent(t, "runTerminate", runTerminate,
			"window.confirm", "showModal", "getElementById")
	})

	t.Run("開くときはbusyとopenでガードする", func(t *testing.T) {
		assertJSContains(t, "confirmDialog", openConfirm,
			"if (confirmState || dialog.open) {",
			`resolve({ status: "cancelled" });`,
			"dialog.showModal();",
			"noteEl.textContent = opts.note || \"\";",
			"noteEl.hidden = !opts.note;",
			`confirmBtn.textContent = opts.confirmLabel || "OK";`,
			"confirmBtn.classList.toggle(\"danger\", !!opts.danger);",
		)
	})

	t.Run("通信中は確定キャンセルEscを禁止する", func(t *testing.T) {
		assertJSContains(t, "runConfirmAction", runAction,
			"if (!state || state.busy) return;",
			"state.busy = true;",
			"setConfirmButtonsDisabled(true);",
			"if (options.trigger) options.trigger.disabled = true;",
			"setConfirmStatus(options.pendingMessage || \"\", true);",
		)
		assertJSContains(t, "cancelConfirm", cancel,
			"if (!state || state.busy) return;",
			"closeDialog(confirmDialogEl);",
			`state.resolve({ status: "cancelled" });`,
		)
		assertJSContains(t, "ensureConfirmDialog", ensure,
			"cancelBtn.addEventListener(\"click\", cancelConfirm);",
			"confirmBtn.addEventListener(\"click\", runConfirmAction);",
			"dialog.addEventListener(\"cancel\", (ev) => {",
			"ev.preventDefault();",
			"cancelConfirm();",
		)
	})

	t.Run("失敗時はダイアログ内にエラーを出して開いたままにする", func(t *testing.T) {
		assertJSContains(t, "hub-ui.js", hubUI,
			`const statusEl = document.getElementById("confirm-dialog-status");`,
			"statusEl.textContent = text || \"\";",
			"statusEl.classList.toggle(\"ng\", !ok);",
		)
		assertSubstringsInOrder(t, runAction,
			`const value = await options.action();`,
			"closeDialog(confirmDialogEl);",
			`state.resolve({ status: "confirmed", value: value });`,
		)
		catchBlock := jsBraceBlock(t, runAction, "} catch (e) {")
		assertJSContains(t, "runConfirmAction catch", catchBlock,
			"state.busy = false;",
			"resetConfirmButtons();",
			"if (options.trigger) options.trigger.disabled = false;",
			"setConfirmStatus(message, false);",
			"if (typeof options.onError === \"function\") options.onError(message);",
		)
		assertJSAbsent(t, "runConfirmAction catch", catchBlock,
			"closeDialog", "confirmState = null")
		if n := strings.Count(runAction, "closeDialog(confirmDialogEl);"); n != 1 {
			t.Errorf("runConfirmAction の closeDialog が %d 個ある (成功時のみ 1 個であること)", n)
		}
	})

	t.Run("showModal非対応時はwindow_confirmへフォールバックする", func(t *testing.T) {
		assertJSContains(t, "confirmDialog", openConfirm,
			"if (!dialog || typeof dialog.showModal !== \"function\") {",
			"return confirmFallback(opts);",
		)
		assertJSContains(t, "confirmFallback", fallback,
			`const text = [options.title, options.message, options.note].filter(Boolean).join("\n");`,
			"if (!window.confirm(text)) return { status: \"cancelled\" };",
			"if (options.trigger) options.trigger.disabled = true;",
			"if (typeof options.onStart === \"function\") options.onStart();",
			"return { status: \"confirmed\", value: value };",
			"if (typeof options.onError === \"function\") options.onError(message);",
			"return { status: \"failed\", message: message };",
		)
	})

	t.Run("閉じるときはremoveAttribute_openへフォールバックする", func(t *testing.T) {
		closeFn := extractJSFunction(t, hubUI, "closeDialog")
		assertJSContains(t, "closeDialog", closeFn,
			"if (typeof dialog.close === \"function\" && dialog.open) dialog.close();",
			`else dialog.removeAttribute("open");`,
		)
	})

	t.Run("partialsと各ページが共通confirmダイアログを使う", func(t *testing.T) {
		partials := readAsset(t, "assets/partials.html")
		assertJSAbsent(t, "partials.html", partials, `define "terminate-dialog"`, `id="terminate-dialog"`)
		dialog := extractHTMLDialog(t, partials, "confirm-dialog")
		assertJSContains(t, "confirm-dialog HTML", dialog,
			`id="confirm-dialog-title"`,
			`id="confirm-dialog-message"`,
			`id="confirm-dialog-note"`,
			`id="confirm-dialog-status"`,
			`id="confirm-dialog-cancel"`,
			`id="confirm-dialog-confirm"`,
		)
		for _, page := range []string{"index.html", "session_detail.html", "sessions.html", "settings.html", "images.html"} {
			html := readAsset(t, "assets/"+page)
			assertJSContains(t, page, html, `{{template "confirm-dialog"}}`)
			assertJSAbsent(t, page, html, "terminate-dialog", "passkey-delete-dialog", "mcp-token-revoke-dialog", "image-remove-dialog")
		}
	})
}

// TestPasskeyDeleteDialogCharacterization は app.js のパスキー削除処理を固定する。
func TestPasskeyDeleteDialogCharacterization(t *testing.T) {
	appJS := readAsset(t, "assets/app.js")
	init := extractJSFunction(t, appJS, "initPasskeyRegister")
	del := extractJSFunction(t, init, "confirmDeletePasskey")

	t.Run("共通ui_confirmで確認し専用ダイアログを持たない", func(t *testing.T) {
		assertJSContains(t, "initPasskeyRegister", init,
			"deleteBtn.addEventListener(\"click\", () => confirmDeletePasskey(item));",
		)
		assertJSAbsent(t, "initPasskeyRegister", init,
			"passkey-delete-dialog", "passkey-delete-message", "passkey-delete-cancel",
			"passkey-delete-confirm", "window.confirm", "deleteBusy", "openDeleteDialog",
			"closeDeleteDialog", "showModal", `addEventListener("cancel"`)
	})

	t.Run("ダイアログ表示内容と非同期処理をui_confirmへ渡す", func(t *testing.T) {
		assertJSContains(t, "confirmDeletePasskey", del,
			"const result = await ui.confirm({",
			`title: "パスキーを削除しますか？"`,
			`message: "パスキー「" + (item.name || "パスキー") + "」を削除します。"`,
			`note: "削除すると、このパスキーではログインできなくなります。"`,
			`confirmLabel: "削除する"`,
			"danger: true,",
			`pendingMessage: "削除しています…"`,
			`onStart: () => setStatus("パスキーを削除しています…", true),`,
			"onError: (msg) => setStatus(msg, false),",
			`fetch("/api/passkeys/delete"`,
			`method: "POST"`,
			`credentials: "same-origin"`,
			`headers: { "Content-Type": "application/json" }`,
			`body: JSON.stringify({ id: item.id })`,
			`"パスキーを削除できませんでした (通信エラー)。"`,
			`"パスキーを削除できませんでした (" + res.status + ")"`,
			`if (result.status !== "confirmed") return;`,
			`setStatus("パスキー「" + item.name + "」を削除しました。", true);`,
			"await loadPasskeys();",
		)
		// 通信中のロックと失敗時の開いたまま動作は共通 confirm 側で行う。
		assertJSAbsent(t, "confirmDeletePasskey", del,
			"deleteDialog", "window.confirm", "showModal", "dialog.close")
	})

	t.Run("settingsは共通partialを使いページ側ステータスを維持する", func(t *testing.T) {
		settings := readAsset(t, "assets/settings.html")
		assertJSContains(t, "settings.html", settings,
			`id="register-status"`,
			`{{template "confirm-dialog"}}`,
		)
		assertJSAbsent(t, "settings.html", settings,
			"passkey-delete-dialog", "mcp-token-revoke-dialog")
	})
}

// TestMCPTokenRevokeDialogCharacterization は mcp-tokens.js の失効確認処理を固定する。
func TestMCPTokenRevokeDialogCharacterization(t *testing.T) {
	mcpJS := readAsset(t, "assets/mcp-tokens.js")
	init := extractJSFunction(t, mcpJS, "initMCPTokens")
	revoke := extractJSFunction(t, init, "confirmRevokeToken")

	t.Run("共通ui_confirmで確認し専用ダイアログを持たない", func(t *testing.T) {
		assertJSContains(t, "initMCPTokens", init,
			"revokeBtn.addEventListener(\"click\", () => confirmRevokeToken(item));",
		)
		assertJSAbsent(t, "initMCPTokens", init,
			"mcp-token-revoke-dialog", "mcp-token-revoke-message",
			"mcp-token-revoke-cancel", "mcp-token-revoke-confirm",
			"window.confirm", "revokeBusy", "openRevokeDialog",
			"closeRevokeDialog", "showModal", `addEventListener("cancel"`)
	})

	t.Run("ダイアログ表示内容と非同期処理をui_confirmへ渡す", func(t *testing.T) {
		assertJSContains(t, "confirmRevokeToken", revoke,
			"const result = await ui.confirm({",
			`title: "MCP トークンを失効しますか？"`,
			`message: "MCP トークン「" + (item.name || "MCP トークン") + "」を失効します。"`,
			`note: "失効すると、このトークンを使う MCP クライアントは接続できなくなります。"`,
			`confirmLabel: "失効する"`,
			"danger: true,",
			`pendingMessage: "失効しています…"`,
			"clearIssued();",
			`setStatus("MCP トークンを失効しています…", true);`,
			"onError: (msg) => setStatus(msg, false),",
			`ui.postJSON("/api/mcp-tokens/revoke", { id: item.id })`,
			`"MCP トークンを失効できませんでした (通信エラー)。"`,
			`"MCP トークンを失効できませんでした (" + res.status + ")"`,
			`if (result.status !== "confirmed") return;`,
			`setStatus("MCP トークン「" + item.name + "」を失効しました。", true);`,
			"await loadTokens();",
		)
		assertJSAbsent(t, "confirmRevokeToken", revoke,
			"revokeDialog", "window.confirm", "showModal", "dialog.close")
	})

	t.Run("settingsは共通partialを使いページ側ステータスを維持する", func(t *testing.T) {
		settings := readAsset(t, "assets/settings.html")
		assertJSContains(t, "settings.html", settings,
			`id="mcp-token-status"`,
			`{{template "confirm-dialog"}}`,
		)
	})
}

// TestImageRemoveDialogCharacterization は images.js のイメージ削除確認処理を固定する。
func TestImageRemoveDialogCharacterization(t *testing.T) {
	imagesJS := readAsset(t, "assets/images.js")
	remove := extractJSFunction(t, imagesJS, "confirmRemove")

	t.Run("共通ui_confirmで確認し専用ダイアログや独自busyを持たない", func(t *testing.T) {
		assertJSContains(t, "images.js", imagesJS,
			"btn.addEventListener(\"click\", () => confirmRemove(img, btn));",
		)
		assertJSAbsent(t, "images.js", imagesJS,
			"image-remove-dialog", "image-remove-message", "image-remove-cancel",
			"image-remove-confirm", "window.confirm", "pendingRemove", "askRemove",
			"dialog.close()", `addEventListener("cancel"`)
		if regexp.MustCompile(`\bbusy\b`).MatchString(imagesJS) {
			t.Error("images.js に独自の busy 管理がある (共通 confirm が持つ)")
		}
	})

	t.Run("表示内容と非同期処理をui_confirmへ渡し確定後に閉じる", func(t *testing.T) {
		assertJSContains(t, "confirmRemove", remove,
			"const result = await ui.confirm({",
			`title: "イメージを削除しますか？"`,
			`message: img.name + " を削除します。"`,
			`note: "削除したイメージは元に戻せません。"`,
			`confirmLabel: "削除する"`,
			"danger: true,",
			`pendingMessage: "削除しています…"`,
			"trigger: trigger,",
			"onError: (msg) => showError(msg),",
			`ui.postJSON("/api/images/remove", { name: img.name })`,
			`"削除できませんでした。"`,
			`ui.errorBody(res, false)`,
			`if (result.status === "confirmed") load();`,
		)
		// 確定と同時に閉じる処理は無く、共通 confirm が action 成功後に閉じる。
		assertJSAbsent(t, "confirmRemove", remove, "dialog.close", "querySelector")
	})

	t.Run("imagesは共通partialを使う", func(t *testing.T) {
		images := readAsset(t, "assets/images.html")
		assertJSContains(t, "images.html", images,
			`{{template "confirm-dialog"}}`,
			"/assets/images.js",
		)
		assertJSAbsent(t, "images.html", images, "image-remove-dialog")
	})
}

// TestStartupLogDialogCopyCharacterization は起動ログダイアログのコピー処理を固定する。
func TestStartupLogDialogCopyCharacterization(t *testing.T) {
	appJS := readAsset(t, "assets/app.js")
	detail := extractJSFunction(t, appJS, "initSessionDetail")
	block := jsBraceBlock(t, detail, "ui.wireCopyButton(startupCopyBtn, {")

	assertJSContains(t, "startup dialog copy", block,
		"getText: () => startupLogText,",
		`target: "button",`,
		`successText: "コピーしました",`,
		`failureText: "コピーできません",`,
		`resetText: "ログをコピー",`,
	)
	// フォールバック選択は渡さず、現行どおり clipboard API 不可時は失敗扱い。
	assertJSAbsent(t, "startup dialog copy", block,
		"fallbackSelect", "selectOnFailure", "navigator.clipboard",
		"execCommand", "setTimeout", "startupCopyBtn.textContent")
}

// TestStartupLogScreenCopyCharacterization は起動ログ画面のコピー処理を固定する。
func TestStartupLogScreenCopyCharacterization(t *testing.T) {
	appJS := readAsset(t, "assets/app.js")
	startup := extractJSFunction(t, appJS, "initStartup")
	block := jsBraceBlock(t, startup, "ui.wireCopyButton(copyBtn, {")

	assertJSContains(t, "startup screen copy", block,
		"getText: () => copied,",
		"fallbackSelect: () => {",
		"const range = document.createRange();",
		"range.selectNodeContents(logEl);",
		"const sel = window.getSelection();",
		"sel.removeAllRanges();",
		"sel.addRange(range);",
		`target: "button",`,
		`successText: "コピーしました",`,
		`failureText: "コピーできません",`,
		`resetText: "ログをコピー",`,
	)
	assertJSAbsent(t, "startup screen copy", block,
		"navigator.clipboard", "execCommand", "setTimeout", "copyBtn.textContent")

	// 共通側の既定は成功・失敗とも 1500ms 後にリセットする。
	hubUI := readAsset(t, "assets/hub-ui.js")
	wire := extractJSFunction(t, hubUI, "wireCopyButton")
	assertJSContains(t, "wireCopyButton", wire,
		"const resetOnFailure = feedback.resetOnFailure !== false;",
		"if (resetMs > 0 && (ok || resetOnFailure)) {",
		"feedback.target === \"status\" ? 0 : 1500",
	)
}

// TestHistoryDialogCopyCharacterization は SSH コマンド全文ダイアログのコピー処理を固定する。
func TestHistoryDialogCopyCharacterization(t *testing.T) {
	appJS := readAsset(t, "assets/app.js")
	wire := extractJSFunction(t, appJS, "wireHistoryDialogOnce")
	block := jsBraceBlock(t, wire, "ui.wireCopyButton(copyBtn, {")

	assertJSContains(t, "history dialog copy", block,
		"getText: () => historyDialogText,",
		`target: "button",`,
		`successText: "コピーしました",`,
		`failureText: "コピーできません",`,
		`resetText: "コピー",`,
	)
	assertJSAbsent(t, "history dialog copy", block,
		"fallbackSelect", "selectOnFailure", "navigator.clipboard",
		"execCommand", "setTimeout", "copyBtn.textContent")
}

// TestMCPTokenCopyCharacterization は mcp-tokens.js のトークンコピー処理を固定する。
func TestMCPTokenCopyCharacterization(t *testing.T) {
	mcpJS := readAsset(t, "assets/mcp-tokens.js")
	init := extractJSFunction(t, mcpJS, "initMCPTokens")
	block := jsBraceBlock(t, init, "ui.wireCopyButton(copyBtn, {")

	assertJSContains(t, "mcp token copy", block,
		"getText: () => (tokenValue && tokenValue.value ? tokenValue.value : null),",
		"fallbackSelect: () => tokenValue.select(),",
		"selectOnFailure: true,",
		`target: "status",`,
		`successText: "トークンをコピーしました。",`,
		`failureText: "コピーできませんでした。表示されたトークンを手動で選択してコピーしてください。",`,
		"showStatus: setStatus,",
	)
	// status 表示は既定で自動リセットしない。
	assertJSAbsent(t, "mcp token copy", block,
		"resetMs", "resetText", "setTimeout", "copyBtn.textContent",
		"navigator.clipboard", "execCommand")

	settings := readAsset(t, "assets/settings.html")
	assertJSContains(t, "settings.html", settings,
		`id="mcp-token-value"`,
		`id="mcp-token-copy"`,
		`id="mcp-token-status"`,
	)
}

// TestHubUIHelpersCharacterization は共通ヘルパーの公開とボタン側の共通化を固定する。
func TestHubUIHelpersCharacterization(t *testing.T) {
	hubUI := readAsset(t, "assets/hub-ui.js")
	assertJSContains(t, "hub-ui.js", hubUI,
		"window.quagentUI = {",
		"confirm: confirmDialog,",
		"wireCopyButton,",
	)

	wire := extractJSFunction(t, hubUI, "wireCopyButton")
	assertJSContains(t, "wireCopyButton", wire,
		"if (navigator.clipboard && navigator.clipboard.writeText) {",
		"await navigator.clipboard.writeText(text);",
		"} else if (typeof options.fallbackSelect === \"function\") {",
		"options.fallbackSelect();",
		`document.execCommand("copy");`,
		`throw new Error("clipboard unavailable");`,
		"if (options.selectOnFailure && typeof options.fallbackSelect === \"function\") {",
		"if (feedback.target === \"status\" && typeof feedback.showStatus === \"function\") {",
		"feedback.showStatus(ok ? feedback.successText : feedback.failureText, ok);",
		"button.textContent = ok ? feedback.successText : feedback.failureText;",
		"if (resetTimer) {",
		"clearTimeout(resetTimer);",
		"const resetText = feedback.resetText !== undefined ? feedback.resetText : initialLabel;",
	)

	// クリップボード処理は各画面スクリプトへ残っていない。
	for _, file := range []string{"assets/app.js", "assets/mcp-tokens.js", "assets/images.js"} {
		src := readAsset(t, file)
		assertJSAbsent(t, file, src, "navigator.clipboard", "document.execCommand")
	}
	assertJSAbsent(t, "app.js", readAsset(t, "assets/app.js"), "window.confirm")
	assertJSAbsent(t, "mcp-tokens.js", readAsset(t, "assets/mcp-tokens.js"), "window.confirm")
	assertJSAbsent(t, "images.js", readAsset(t, "assets/images.js"), "window.confirm")
}
