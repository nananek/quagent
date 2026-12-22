package hub

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"time"

	"github.com/nananek/quagent/internal/console"
	"github.com/nananek/quagent/internal/image"
)

// イメージ管理画面 (運用者専用)。ベースイメージの一覧・更新 (焼き込み)・
// 削除を hub の画面から行う。MCP には出さない。

const (
	// maxImageAPIBody はイメージ操作 API が受け取る JSON の上限。
	maxImageAPIBody = 8 << 10
	// maxImageBuildLogBytes は焼き込みの進捗ログをメモリに保持する上限
	// (起動ログと同じ)。
	maxImageBuildLogBytes = 64 << 10
	// 焼き込みの既定の資源 (CLI の `quagent image build` の既定と同じ)。
	defaultImageBuildCPUs   = 4
	defaultImageBuildMemMiB = 4096
)

// イメージの焼き込みの状態。
const (
	imageBuildRunning   = "running"
	imageBuildSucceeded = "succeeded"
	imageBuildFailed    = "failed"
)

// imageBuildState は進行中または直近の焼き込みの状態。hub のメモリにだけ置く。
type imageBuildState struct {
	recipe     string
	state      string
	errMsg     string
	log        []byte
	truncated  bool
	startedAt  time.Time
	finishedAt time.Time
}

// imageInfo はイメージ 1 件分の JSON。
type imageInfo struct {
	Name     string `json:"name"`
	Built    string `json:"built"`
	Size     int64  `json:"size"`
	Version  int    `json:"version"`
	Firmware string `json:"firmware,omitempty"`
	Latest   bool   `json:"latest"`
	InUse    bool   `json:"in_use"`
}

// recipeInfo はレシピ 1 件分 (説明とイメージ一覧) の JSON。
type recipeInfo struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Details     string      `json:"details,omitempty"`
	Source      string      `json:"source"`
	Images      []imageInfo `json:"images"`
}

// imageBuildInfo は焼き込みの状態の JSON。
type imageBuildInfo struct {
	Running   bool   `json:"running"`
	State     string `json:"state,omitempty"`
	Recipe    string `json:"recipe,omitempty"`
	Error     string `json:"error,omitempty"`
	Log       string `json:"log"`
	StartedAt string `json:"started_at,omitempty"`
	EndedAt   string `json:"finished_at,omitempty"`
}

// imagesView は GET /api/images の応答。
type imagesView struct {
	Recipes []recipeInfo   `json:"recipes"`
	Build   imageBuildInfo `json:"build"`
}

// handleImagesPage はイメージ管理画面を返す。設定画面と同じく運用者だけに
// 見せる。
func (s *Server) handleImagesPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "GET で呼んでください", http.StatusMethodNotAllowed)
		return
	}
	kind, _ := s.authenticate(r)
	switch kind {
	case authOperator:
		s.renderImages(w)
	case authNone:
		s.renderLogin(w, http.StatusUnauthorized)
	default:
		s.unauthorized(w)
	}
}

// renderImages はイメージ管理画面を返す。一覧は JS が /api/images から取る。
func (s *Server) renderImages(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = imagesTemplate.Execute(w, map[string]string{"Host": s.displayHost()})
}

// collectImages はレシピとイメージの一覧を API 用に組み立てる。
func (s *Server) collectImages() (imagesView, error) {
	view := imagesView{Recipes: []recipeInfo{}, Build: s.imageBuildInfo()}
	recipes, err := image.Recipes()
	if err != nil {
		return view, err
	}
	for _, r := range recipes {
		info := recipeInfo{
			Name: r.Name, Description: r.Description, Details: r.Details,
			Source: r.Source, Images: []imageInfo{},
		}
		imgs, err := image.List(r.Name)
		if err != nil {
			return view, err
		}
		for i, img := range imgs {
			info.Images = append(info.Images, imageInfo{
				Name:     filepath.Base(img.Path),
				Built:    img.Built.UTC().Format(time.RFC3339),
				Size:     img.Size,
				Version:  img.Version,
				Firmware: img.Firmware,
				Latest:   i == 0,
				InUse:    s.launchImageInUse(img.Path),
			})
		}
		view.Recipes = append(view.Recipes, info)
	}
	view.Build = s.imageBuildInfo()
	return view, nil
}

// handleImagesAPI はレシピとイメージの一覧と、焼き込みの状態を返す
// (GET /api/images)。運用者専用。
func (s *Server) handleImagesAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "GET で呼んでください", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireOperator(w, r) {
		return
	}
	view, err := s.collectImages()
	if err != nil {
		s.logf("イメージの一覧を作れない: %v", err)
		http.Error(w, "イメージの一覧を作れない", http.StatusInternalServerError)
		return
	}
	writeJSON(w, view)
}

// imageBuildFunc は焼き込みの実体を返す (設定で差し替え可能)。
func (s *Server) imageBuildFunc() func(image.Recipe, image.BuildOpts, io.Writer) (image.Image, error) {
	if s.cfg.ImageBuild != nil {
		return s.cfg.ImageBuild
	}
	return image.Build
}

// imageBuildRunning は焼き込みが実行中かを返す。
func (s *Server) imageBuildRunning() bool {
	s.imageBuildMu.Lock()
	defer s.imageBuildMu.Unlock()
	return s.imageBuild != nil && s.imageBuild.state == imageBuildRunning
}

// imageBuildInfo は焼き込みの状態のスナップショットを返す。
func (s *Server) imageBuildInfo() imageBuildInfo {
	s.imageBuildMu.Lock()
	defer s.imageBuildMu.Unlock()
	info := imageBuildInfo{Log: ""}
	if s.imageBuild == nil {
		return info
	}
	b := s.imageBuild
	info.Running = b.state == imageBuildRunning
	info.State = b.state
	info.Recipe = b.recipe
	info.Error = console.Sanitize(b.errMsg)
	info.Log = console.Sanitize(string(b.log))
	if b.truncated {
		if info.Log != "" && info.Log[len(info.Log)-1] != '\n' {
			info.Log += "\n"
		}
		info.Log += "… (進捗ログが長すぎるため、以降は省略されました)\n"
	}
	if !b.startedAt.IsZero() {
		info.StartedAt = b.startedAt.UTC().Format(time.RFC3339)
	}
	if !b.finishedAt.IsZero() {
		info.EndedAt = b.finishedAt.UTC().Format(time.RFC3339)
	}
	return info
}

// imageBuildWriter は焼き込みの進捗を現在の状態へ追記する writer。
type imageBuildWriter struct{ s *Server }

func (w imageBuildWriter) Write(p []byte) (int, error) {
	w.s.imageBuildMu.Lock()
	defer w.s.imageBuildMu.Unlock()
	b := w.s.imageBuild
	if b == nil || b.state != imageBuildRunning {
		return len(p), nil
	}
	room := maxImageBuildLogBytes - len(b.log)
	if room <= 0 {
		b.truncated = true
		return len(p), nil
	}
	n := min(len(p), room)
	b.log = append(b.log, p[:n]...)
	if n < len(p) {
		b.truncated = true
	}
	return len(p), nil
}

// finishImageBuild は焼き込みの終了を記録する。
func (s *Server) finishImageBuild(err error) {
	s.imageBuildMu.Lock()
	defer s.imageBuildMu.Unlock()
	if s.imageBuild == nil {
		return
	}
	s.imageBuild.finishedAt = time.Now()
	if err != nil {
		s.imageBuild.state = imageBuildFailed
		s.imageBuild.errMsg = err.Error()
		return
	}
	s.imageBuild.state = imageBuildSucceeded
}

// imageBuildReq は POST /api/images/build の本文。
type imageBuildReq struct {
	Recipe  string `json:"recipe"`
	Refresh bool   `json:"refresh"`
}

// handleImageBuild はベースイメージの更新 (焼き込み) を開始する
// (POST /api/images/build)。同時に 1 件だけ。進捗は GET /api/images の
// build.log で追える。
func (s *Server) handleImageBuild(w http.ResponseWriter, r *http.Request) {
	if !s.requirePost(w, r) {
		return
	}
	if !s.checkOrigin(w, r) {
		return
	}
	if !s.requireOperator(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxImageAPIBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req imageBuildReq
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "リクエストを読めない", http.StatusBadRequest)
		return
	}
	recipe, err := image.FindRecipe(req.Recipe)
	if err != nil {
		http.Error(w, "レシピが無い: "+req.Recipe, http.StatusBadRequest)
		return
	}
	s.imageBuildMu.Lock()
	if s.imageBuild != nil && s.imageBuild.state == imageBuildRunning {
		running := s.imageBuild.recipe
		s.imageBuildMu.Unlock()
		http.Error(w, fmt.Sprintf("イメージの更新が実行中 (%s)。終わるまで待ってください", running), http.StatusConflict)
		return
	}
	s.imageBuild = &imageBuildState{
		recipe: recipe.Name, state: imageBuildRunning, startedAt: time.Now(),
	}
	s.imageBuildMu.Unlock()

	build := s.imageBuildFunc()
	opts := image.BuildOpts{CPUs: defaultImageBuildCPUs, MemMiB: defaultImageBuildMemMiB, Refresh: req.Refresh}
	go func() {
		_, err := build(recipe, opts, imageBuildWriter{s: s})
		s.finishImageBuild(err)
		if err != nil {
			s.logf("イメージの更新に失敗した (%s): %v", recipe.Name, err)
		}
	}()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(s.imageBuildInfo())
}

// imageRemoveReq は POST /api/images/remove の本文。イメージはファイル名で指定する。
type imageRemoveReq struct {
	Name string `json:"name"`
}

// handleImageRemove は焼いたイメージを 1 件削除する (POST /api/images/remove)。
// 最新のイメージと、使用中 (hub が起動した run が使っている) イメージと、
// 焼き込みの実行中は削除できない。
func (s *Server) handleImageRemove(w http.ResponseWriter, r *http.Request) {
	if !s.requirePost(w, r) {
		return
	}
	if !s.checkOrigin(w, r) {
		return
	}
	if !s.requireOperator(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxImageAPIBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req imageRemoveReq
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "リクエストを読めない", http.StatusBadRequest)
		return
	}
	if req.Name == "" || filepath.Base(req.Name) != req.Name {
		http.Error(w, "イメージの名前が不正", http.StatusBadRequest)
		return
	}
	if s.imageBuildRunning() {
		http.Error(w, "イメージの更新が実行中。終わるまで待ってください", http.StatusConflict)
		return
	}
	imgs, err := image.List("")
	if err != nil {
		s.logf("イメージの一覧を読めない: %v", err)
		http.Error(w, "イメージの一覧を読めない", http.StatusInternalServerError)
		return
	}
	var target *image.Image
	for i := range imgs {
		if filepath.Base(imgs[i].Path) == req.Name {
			target = &imgs[i]
			break
		}
	}
	if target == nil {
		http.Error(w, "そのイメージは無い: "+req.Name, http.StatusNotFound)
		return
	}
	if latest, err := image.Latest(target.Recipe); err == nil && latest.Path == target.Path {
		http.Error(w, "最新のイメージは削除できない", http.StatusBadRequest)
		return
	}
	if s.launchImageInUse(target.Path) {
		http.Error(w, "使用中のイメージは削除できない", http.StatusConflict)
		return
	}
	if err := image.Remove(*target); err != nil {
		s.logf("イメージを削除できない (%s): %v", target.Path, err)
		http.Error(w, "イメージを削除できない", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
