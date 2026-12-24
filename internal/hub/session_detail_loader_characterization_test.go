package hub

import (
	"regexp"
	"strings"
	"testing"
)

// このファイルのテストは DRY 項目 16 の第 2 段階として、セッション詳細取得を
// 共通ローダ createSessionDetailLoader へ集約した後の挙動を固定する。端末画面
// (initTerminalDetails) と構造化画面 (initSessionDetail) が同じローダを使うこと、
// ローダの連番ガード・戻り値・文言、各画面の取得タイミングとポーリングを、
// 配信資産の文字列を Go 側で検査して確認する。

// matchJSBrace は open の "{" に対応する "}" の位置を返す。
// 文字列・テンプレート文字列・コメント中の波括弧は数えない。
func matchJSBrace(src string, open int) int {
	depth := 0
	for i := open; i < len(src); i++ {
		c := src[i]
		switch c {
		case '/':
			if i+1 < len(src) && src[i+1] == '/' {
				j := i + 2
				for j < len(src) && src[j] != '\n' {
					j++
				}
				i = j - 1
				continue
			}
			if i+1 < len(src) && src[i+1] == '*' {
				j := i + 2
				for j+1 < len(src) && !(src[j] == '*' && src[j+1] == '/') {
					j++
				}
				if j+1 >= len(src) {
					return -1
				}
				i = j + 1
				continue
			}
		case '"', '\'', '`':
			quote := c
			j := i + 1
			for j < len(src) {
				if src[j] == '\\' {
					j += 2
					continue
				}
				if src[j] == quote {
					break
				}
				j++
			}
			if j >= len(src) {
				return -1
			}
			i = j
			continue
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// matchJSParen は open の "(" に対応する ")" の位置を返す。
func matchJSParen(src string, open int) int {
	depth := 0
	for i := open; i < len(src); i++ {
		c := src[i]
		switch c {
		case '/':
			if i+1 < len(src) && src[i+1] == '/' {
				j := i + 2
				for j < len(src) && src[j] != '\n' {
					j++
				}
				i = j - 1
				continue
			}
			if i+1 < len(src) && src[i+1] == '*' {
				j := i + 2
				for j+1 < len(src) && !(src[j] == '*' && src[j+1] == '/') {
					j++
				}
				if j+1 >= len(src) {
					return -1
				}
				i = j + 1
				continue
			}
		case '"', '\'', '`':
			quote := c
			j := i + 1
			for j < len(src) {
				if src[j] == '\\' {
					j += 2
					continue
				}
				if src[j] == quote {
					break
				}
				j++
			}
			if j >= len(src) {
				return -1
			}
			i = j
			continue
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// extractJSFunction は function NAME(...) { ... } の宣言全体を返す。
func extractJSFunction(t *testing.T, src, name string) string {
	t.Helper()
	re := regexp.MustCompile(`(?m)^[ \t]*(?:async[ \t]+)?function[ \t]+` + regexp.QuoteMeta(name) + `[ \t]*\(`)
	locs := re.FindAllStringIndex(src, -1)
	if len(locs) != 1 {
		t.Fatalf("app.js の function %s 定義が %d 個ある (1 個であること)", name, len(locs))
	}
	start := locs[0][0]
	openParen := locs[0][1] - 1
	closeParen := matchJSParen(src, openParen)
	if closeParen < 0 {
		t.Fatalf("function %s の引数リストが閉じていない", name)
	}
	openRel := strings.Index(src[closeParen+1:], "{")
	if openRel < 0 {
		t.Fatalf("function %s に開始波括弧が無い", name)
	}
	open := closeParen + 1 + openRel
	end := matchJSBrace(src, open)
	if end < 0 {
		t.Fatalf("function %s の終了波括弧が見つからない", name)
	}
	return src[start : end+1]
}

// jsBraceBlock は marker から始まる最初の {...} ブロックを返す。
func jsBraceBlock(t *testing.T, src, marker string) string {
	t.Helper()
	if n := strings.Count(src, marker); n != 1 {
		t.Fatalf("マーカー %q が %d 個ある (1 個であること)", marker, n)
	}
	start := strings.Index(src, marker)
	openRel := strings.Index(src[start:], "{")
	if openRel < 0 {
		t.Fatalf("マーカー %q に開始波括弧が無い", marker)
	}
	open := start + openRel
	end := matchJSBrace(src, open)
	if end < 0 {
		t.Fatalf("マーカー %q の終了波括弧が見つからない", marker)
	}
	return src[start : end+1]
}

func assertSubstringsInOrder(t *testing.T, src string, parts ...string) {
	t.Helper()
	prev := -1
	for _, part := range parts {
		pos := strings.Index(src, part)
		if pos < 0 {
			t.Errorf("必要な記述 %q が無い", part)
			continue
		}
		if pos <= prev {
			t.Errorf("記述 %q の順序が想定と違う", part)
		}
		prev = pos
	}
}

// TestTerminalDetailLoaderCharacterization は端末画面の詳細取得
// (initTerminalDetails) の現行挙動を固定する。
func TestTerminalDetailLoaderCharacterization(t *testing.T) {
	appJS := readAsset(t, "assets/app.js")
	terminal := extractJSFunction(t, appJS, "initTerminalDetails")

	t.Run("詳細クリックごとにloader_load_trueを呼ぶ", func(t *testing.T) {
		if !strings.Contains(terminal, `openBtn.addEventListener("click", openDetails);`) {
			t.Fatal("詳細ボタンのクリックに openDetails が登録されていない")
		}
		openDetails := extractJSFunction(t, appJS, "openDetails")
		if strings.Count(openDetails, "loader.load(true);") != 1 {
			t.Fatal("openDetails が loader.load(true); を 1 回呼んでいない")
		}
		loadCallPos := strings.Index(openDetails, "loader.load(true);")
		openIf := jsBraceBlock(t, openDetails, "if (!detailsDialog.open) {")
		openIfStart := strings.Index(openDetails, "if (!detailsDialog.open) {")
		openIfEnd := openIfStart + len(openIf)
		if loadCallPos <= openIfEnd {
			t.Error("loader.load(true); がダイアログを開く分岐の中にあり、開いているときのクリックで呼ばれない")
		}
		if !strings.Contains(terminal, "if (retryBtn) retryBtn.addEventListener(\"click\", () => loader.load(true));") {
			t.Error("再読み込みボタンが loader.load(true) を呼ばない")
		}
		if strings.Contains(terminal, "loader.load(false)") {
			t.Error("端末側は常に showLoading=true で取得する必要がある")
		}
	})

	t.Run("共有ローダを使いonSuccessで詳細項目と終了ボタンを順に反映する", func(t *testing.T) {
		loaderCall := jsBraceBlock(t, terminal, "const loader = createSessionDetailLoader({")
		for _, want := range []string{
			"id: id,",
			"loading: loadingEl,",
			"missing: missingEl,",
			"error: errorEl,",
			"errorMsg: errorMsgEl,",
			"content: contentEl,",
		} {
			if !strings.Contains(loaderCall, want) {
				t.Errorf("端末側のローダ設定に %q が無い", want)
			}
		}
		onSuccess := jsBraceBlock(t, loaderCall, "onSuccess: (data) => {")
		assertSubstringsInOrder(t, onSuccess, "applyDetailFields(data);", "syncTerminateButton(terminateBtn, data);")
		if strings.Count(onSuccess, "applyDetailFields(data);") != 1 ||
			strings.Count(onSuccess, "syncTerminateButton(terminateBtn, data);") != 1 {
			t.Error("端末側 onSuccess の詳細反映・終了ボタン同期がちょうど 1 回ずつでない")
		}
		if strings.Contains(terminal, "function loadDetail(") || strings.Contains(terminal, "let requestSeq") {
			t.Error("端末側に旧 loadDetail または独自の連番ガードが残っている")
		}
	})

	t.Run("loaderの戻り値は使われていない", func(t *testing.T) {
		if regexp.MustCompile(`\b(?:=|await|return)\s*loader\.load\b`).MatchString(terminal) {
			t.Error("loader.load の戻り値が代入・await・return されている (現行は未使用)")
		}
		if regexp.MustCompile(`loader\.load\([^)]*\)\s*\.`).MatchString(terminal) {
			t.Error("loader.load の戻り値のメソッドが呼ばれている (現行は未使用)")
		}
	})
}

// TestStructuredDetailLoaderCharacterization は構造化画面の詳細取得
// (initSessionDetail) の現行挙動を固定する。
func TestStructuredDetailLoaderCharacterization(t *testing.T) {
	appJS := readAsset(t, "assets/app.js")
	detail := extractJSFunction(t, appJS, "initSessionDetail")
	loader := extractJSFunction(t, appJS, "createSessionDetailLoader")

	t.Run("取得タイミングと成功後の初期化順序", func(t *testing.T) {
		// ページ読み込み時は initSessionDetail の末尾で loader.load(true) を呼ぶ。
		const initialCall = "loader.load(true);"
		lastCall := strings.LastIndex(detail, initialCall)
		if lastCall < 0 {
			t.Fatal("initSessionDetail に loader.load(true) が無い")
		}
		if tail := strings.TrimSpace(detail[lastCall+len(initialCall):]); tail != "}" {
			t.Errorf("初回の loader.load(true) が initSessionDetail の末尾に無い (残り: %q)", tail)
		}
		if !strings.Contains(detail, `if (retryBtn) retryBtn.addEventListener("click", () => loader.load(true));`) {
			t.Error("再試行ボタンが loader.load(true) を呼ばない")
		}
		if !strings.Contains(detail, "loader.load(false);\n        if (!detailsDialog.open) detailsDialog.showModal();") {
			t.Error("詳細ダイアログを開くときに loader.load(false) を先に呼ぶ現行順序が変わった")
		}

		loaderCall := jsBraceBlock(t, detail, "const loader = createSessionDetailLoader({")
		onSuccess := jsBraceBlock(t, loaderCall, "onSuccess: (data) => {")
		assertSubstringsInOrder(t, onSuccess,
			"renderDetail(data);",
			"startTerminalComponent();",
			"startApprovalsOnce();",
			"startRemoteHistoryOnce(id);",
		)
		for _, want := range []string{
			"renderDetail(data);",
			"startTerminalComponent();",
			"startApprovalsOnce();",
			"startRemoteHistoryOnce(id);",
		} {
			if n := strings.Count(onSuccess, want); n != 1 {
				t.Errorf("構造化側 onSuccess の %q の呼び出しが %d 個ある (1 個であること)", want, n)
			}
		}
	})

	t.Run("共有ローダの連番ガードを使う_不具合修正", func(t *testing.T) {
		if strings.Count(detail, "const loader = createSessionDetailLoader({") != 1 {
			t.Fatal("構造化画面が共有ローダを 1 回生成していない")
		}
		if strings.Contains(detail, "function fetchDetail(") {
			t.Error("構造化側に旧 fetchDetail が残っている")
		}
		if strings.Contains(detail, "requestSeq") || regexp.MustCompile(`\bseq\b`).MatchString(detail) {
			t.Error("構造化側に独自の連番ガードがある (ローダ側へ集約する不具合修正)")
		}
		if strings.Contains(loader, "if (seq !== requestSeq) return \"stale\";") == false {
			t.Error("共有ローダに連番ガードが無い")
		}
	})

	t.Run("終了後ポーリング500msと404時の文言書き換え", func(t *testing.T) {
		load := extractJSFunction(t, loader, "load")
		notFound := jsBraceBlock(t, load, "if (res.status === 404) {")
		if !strings.Contains(notFound, "showElement(missing, true);") ||
			!strings.Contains(notFound, `return "gone";`) {
			t.Fatal("共有ローダの 404 分岐が missing 表示と gone 返却をしていない")
		}

		const pollMarker = "pollTimer = setInterval(async () => {"
		if n := strings.Count(detail, pollMarker); n != 1 {
			t.Fatalf("終了後ポーリングの setInterval が %d 個ある (1 個であること)", n)
		}
		start := strings.Index(detail, pollMarker)
		openRel := strings.Index(detail[start:], "{")
		if openRel < 0 {
			t.Fatal("ポーリングコールバックに開始波括弧が無い")
		}
		open := start + openRel
		closePos := matchJSBrace(detail, open)
		if closePos < 0 {
			t.Fatal("ポーリングコールバックの終了波括弧が見つからない")
		}
		tailEnd := strings.Index(detail[closePos+1:], "\n")
		if tailEnd < 0 {
			tailEnd = len(detail) - (closePos + 1)
		}
		if tail := strings.TrimSpace(detail[closePos+1 : closePos+1+tailEnd]); tail != ", 500);" {
			t.Errorf("終了後ポーリングの間隔指定 = %q, want \", 500);\"", tail)
		}

		callback := detail[start : closePos+1]
		if !strings.Contains(callback, "const result = await loader.load(false);") {
			t.Error("ポーリングが loader.load(false) を呼んでいない")
		}
		goneBlock := jsBraceBlock(t, callback, `if (result === "gone") {`)
		if !strings.Contains(goneBlock, "stopPolling();") {
			t.Error("gone 返却時にポーリングを停止していない")
		}
		if !strings.Contains(goneBlock, `if (missingMsgEl) missingMsgEl.textContent = "セッションを終了しました。";`) {
			t.Error("gone 返却時に missing 文言を「セッションを終了しました。」へ書き換えていない")
		}
	})
}

// TestSharedSessionDetailLoaderCharacterization は共通ローダ
// createSessionDetailLoader の現行挙動を固定する。
func TestSharedSessionDetailLoaderCharacterization(t *testing.T) {
	appJS := readAsset(t, "assets/app.js")
	loader := extractJSFunction(t, appJS, "createSessionDetailLoader")
	load := extractJSFunction(t, loader, "load")

	t.Run("showLoading制御とインターフェース", func(t *testing.T) {
		if !strings.Contains(loader, "function createSessionDetailLoader({ id, elements, onSuccess }) {") {
			t.Fatal("createSessionDetailLoader の引数が { id, elements, onSuccess } でない")
		}
		if !strings.Contains(loader, "const { loading, missing, error, errorMsg, content } = elements;") {
			t.Error("ローダが elements の loading/missing/error/errorMsg/content を受け取っていない")
		}
		if !strings.Contains(loader, "return { load };") {
			t.Error("ローダが { load } を返していない")
		}
		if !strings.Contains(load, "async function load(showLoading) {") {
			t.Error("load が async function load(showLoading) でない")
		}
		loadingGate := jsBraceBlock(t, load, "if (showLoading) {")
		for _, want := range []string{
			"showElement(loading, true);",
			"showElement(missing, false);",
			"showElement(error, false);",
			"showElement(content, false);",
		} {
			if !strings.Contains(loadingGate, want) {
				t.Errorf("showLoading による表示制御に %q が無い", want)
			}
		}
		if n := strings.Count(load, "showElement(loading, true);"); n != 1 {
			t.Errorf("load でローディングを出す箇所が %d 個ある (showLoading の分岐内 1 個であること)", n)
		}
		preTry := load[:strings.Index(load, "try {")]
		if strings.Contains(strings.Replace(preTry, loadingGate, "", 1), "showElement(") {
			t.Error("showLoading=false のときも開始時に要素へ触れている")
		}
	})

	t.Run("戻り値_staleを含む4種", func(t *testing.T) {
		var gotReturns []string
		returnRe := regexp.MustCompile(`\breturn[ \t]+("[^"]+");`)
		for _, m := range returnRe.FindAllStringSubmatch(load, -1) {
			gotReturns = append(gotReturns, "return "+m[1]+";")
		}
		wantReturns := []string{
			`return "stale";`,
			`return "gone";`,
			`return "stale";`,
			`return "error";`,
			`return "stale";`,
			`return "ok";`,
			`return "stale";`,
			`return "error";`,
		}
		if strings.Join(gotReturns, "|") != strings.Join(wantReturns, "|") {
			t.Errorf("ローダの return = %v, want %v", gotReturns, wantReturns)
		}
	})

	t.Run("文言を現行どおり維持する", func(t *testing.T) {
		nonOK := jsBraceBlock(t, load, "if (!res.ok) {")
		if !strings.Contains(nonOK, `errorMsg.textContent = "セッションの詳細を取得できませんでした (" + res.status + ")" +`) ||
			!strings.Contains(nonOK, `(detail ? ": " + detail : "");`) {
			t.Error("HTTP エラー時の詳細メッセージ文言が変わった")
		}
		catchBlock := jsBraceBlock(t, load, "catch (e) {")
		if !strings.Contains(catchBlock, `errorMsg.textContent = "セッションの詳細を取得できませんでした (通信エラー)。";`) {
			t.Error("通信エラー時のメッセージ文言が変わった")
		}
	})

	t.Run("連番ガードの不具合修正_errorBody後も再チェックし古い応答は要素に触れずstale", func(t *testing.T) {
		if !strings.Contains(loader, "let requestSeq = 0;") {
			t.Fatal("ローダに requestSeq の初期化が無い")
		}
		if !strings.Contains(load, "const seq = ++requestSeq;") {
			t.Fatal("load が requestSeq を採番していない")
		}
		const staleCheck = `if (seq !== requestSeq) return "stale";`
		if n := strings.Count(load, staleCheck); n != 4 {
			t.Errorf("seq ガードの stale 返却が %d 個ある (応答後・errorBody 後・JSON 後・catch の 4 個であること)", n)
		}

		fetchPos := strings.Index(load, `const res = await fetch("/api/sessions/`)
		if fetchPos < 0 {
			t.Fatal("load がセッション詳細 API を取得していない")
		}
		respCheckRel := strings.Index(load[fetchPos:], staleCheck)
		if respCheckRel < 0 {
			t.Fatal("load に応答受信後の seq チェックが無い")
		}
		respCheckPos := fetchPos + respCheckRel
		notFoundPos := strings.Index(load, "if (res.status === 404)")
		if notFoundPos < 0 || !(fetchPos < respCheckPos && respCheckPos < notFoundPos) {
			t.Error("応答受信後の seq チェックが 404 判定より前に無い")
		}

		nonOK := jsBraceBlock(t, load, "if (!res.ok) {")
		errorBodyPos := strings.Index(nonOK, "const detail = await errorBody(res);")
		if errorBodyPos < 0 {
			t.Fatal("load の !res.ok 分岐が errorBody(res) を待っていない")
		}
		errorBodyCheckRel := strings.Index(nonOK[errorBodyPos:], staleCheck)
		if errorBodyCheckRel < 0 {
			t.Fatal("errorBody(res) を await した後の seq 再チェックが無い (不具合修正)")
		}
		errorBodyCheckPos := errorBodyPos + errorBodyCheckRel
		errorBodyFirstTouchRel := strings.Index(nonOK[errorBodyPos:], "showElement(")
		if errorBodyFirstTouchRel < 0 {
			t.Fatal("load の !res.ok 分岐に要素表示が無い")
		}
		if errorBodyCheckPos >= errorBodyPos+errorBodyFirstTouchRel {
			t.Error("errorBody 後の seq チェックより前に要素へ触れている")
		}
		if !strings.Contains(nonOK[errorBodyPos:errorBodyCheckPos], "const detail = await errorBody(res);") {
			t.Error("errorBody の再チェック位置が errorBody の await より前にある")
		}

		jsonPos := strings.Index(load, "const data = await res.json();")
		if jsonPos < 0 {
			t.Fatal("load が応答 JSON を解決していない")
		}
		jsonCheckRel := strings.Index(load[jsonPos:], staleCheck)
		if jsonCheckRel < 0 {
			t.Fatal("load に JSON 解決後の seq チェックが無い")
		}
		jsonCheckPos := jsonPos + jsonCheckRel
		jsonContentPos := strings.Index(load[jsonPos:], "showElement(content, true);")
		if jsonContentPos < 0 {
			t.Fatal("load の成功経路に content 表示が無い")
		}
		if jsonCheckPos >= jsonPos+jsonContentPos {
			t.Error("JSON 解決後の seq チェックより前に要素へ触れている")
		}
		successPath := load[jsonPos:]
		firstStalePos := strings.Index(successPath, staleCheck)
		firstTouchPos := strings.Index(successPath, "showElement(")
		onSuccessPos := strings.Index(successPath, "onSuccess(data);")
		if firstStalePos < 0 || firstTouchPos < 0 || onSuccessPos < 0 {
			t.Error("成功経路の stale チェック・要素更新・onSuccess のいずれかが無い")
		} else if !(firstStalePos < firstTouchPos && firstStalePos < onSuccessPos) {
			t.Error("古い応答が要素更新や onSuccess より前に捨てられていない")
		}

		catchBlock := jsBraceBlock(t, load, "catch (e) {")
		catchBody := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(catchBlock), "catch (e) {"))
		if !strings.HasPrefix(catchBody, staleCheck) {
			t.Error("catch 節の先頭で古い応答を stale として捨てていない")
		}
	})

	t.Run("正常系の要素出し分けとonSuccess呼び出し", func(t *testing.T) {
		jsonPos := strings.Index(load, "const data = await res.json();")
		okPos := strings.Index(load, `return "ok";`)
		if jsonPos < 0 || okPos <= jsonPos {
			t.Fatal("load の成功経路が JSON 解決から ok 返却までを読めない")
		}
		successPath := load[jsonPos:okPos]
		assertSubstringsInOrder(t, successPath,
			"showElement(loading, false);",
			"showElement(error, false);",
			"showElement(missing, false);",
			"showElement(content, true);",
			"onSuccess(data);",
		)
	})
}

// TestSharedDetailHelpersDefinedOnce は端末画面と構造化画面で共有する
// applyDetailFields と syncTerminateButton の定義が 1 回だけであることを固定する。
func TestSharedDetailHelpersDefinedOnce(t *testing.T) {
	appJS := readAsset(t, "assets/app.js")
	for _, name := range []string{"applyDetailFields", "syncTerminateButton"} {
		re := regexp.MustCompile(`(?m)^[ \t]*(?:async[ \t]+)?function[ \t]+` + regexp.QuoteMeta(name) + `[ \t]*\(`)
		if got := len(re.FindAllStringIndex(appJS, -1)); got != 1 {
			t.Errorf("function %s の定義が %d 個ある (1 個であること)", name, got)
		}
	}
}
