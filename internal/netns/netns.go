// Package netns は qemu を host 側 egress 制限つきの unprivileged netns で動かす。
//
// quagent 自身を `unshare -Urm` で再実行し (user + mount ns)、その中に子 netns を
// 作って qemu を入れる。qemu が外へ張る socket は子 netns の nftables を通る。
// ルールは qemu の外側にあるので guest の root からは見えず、改変もできない。
//
//	qemu ── tap0 ──► slirp4netns ──► host (uplink)
//	└ nftables (子 netns): DNS と allow set 以外を reject
package netns

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/nananek/quagent/internal/cgroup"
	"github.com/nananek/quagent/internal/headerpolicy"
)

// ChildCommand は再実行時の隠しサブコマンド名。
const ChildCommand = "__netns"

// Spec はランチャに渡す設定。
type Spec struct {
	WorkDir string `json:"work_dir"`
	// DNS は上流のリゾルバ。子 netns 内の DNS サーバーが許可ドメインの問い合わせだけ転送する。
	DNS string `json:"dns"`
	// Allow は最初から期限なしで許可するドメインのパターン。
	Allow []string `json:"allow"`
	// TerminateHTTPS は許可した行き先への TLS を終端し、平文に戻したリクエストの
	// ヘッダを絞ってから転送する。CACertPEM / CAKeyPEM はその使い捨て CA。
	TerminateHTTPS bool   `json:"terminate_https,omitempty"`
	CACertPEM      string `json:"ca_cert_pem,omitempty"`
	CAKeyPEM       string `json:"ca_key_pem,omitempty"`
	// PassthroughHTTPS は TLS 終端せず素通しする行き先のパターン (証明書を固定する
	// クライアント向け)。SNI/Host の確認だけは続ける。TerminateHTTPS のときだけ使う。
	PassthroughHTTPS []string `json:"passthrough_https,omitempty"`
	// HeaderPolicy が有効なら、終端した (または平文の) リクエストのヘッダを絞り、
	// User-Agent を固定する。
	HeaderPolicy *headerpolicy.Policy `json:"header_policy,omitempty"`
	// DLPEnabled は機密情報漏洩を検知・阻止するコンテンツ検査を有効化する。
	DLPEnabled bool `json:"dlp_enabled,omitempty"`
	// BaseDisk は backing file (base.qcow2) のパス。ホスト側ディレクトリ隔離で
	// 読み取り許可に含めるために使う。
	BaseDisk string `json:"base_disk,omitempty"`
	// DataDiskPaths は追加ディスクのパス一覧。Landlock の書き込み許可に使う。
	DataDiskPaths []string `json:"data_disk_paths,omitempty"`
	// DisableHostSandbox を true にすると、ホスト側 QEMU サンドボックス
	// (名前空間分離、Landlock、Seccomp、ディレクトリ隔離) を無効化する。
	DisableHostSandbox bool `json:"disable_host_sandbox,omitempty"`
	// Nice は QEMU プロセスのスケジューリング優先度。
	Nice int `json:"nice,omitempty"`
	// OOMScoreAdj は OOM 発生時の優先身代わりスコア。
	OOMScoreAdj int `json:"oom_score_adj,omitempty"`
	// CPUQuotaPercent はホスト側 CPU 占有上限率 (cgroups v2)。
	CPUQuotaPercent int `json:"cpu_quota_percent,omitempty"`
	// MemMiB は VM メモリ割当。
	MemMiB int `json:"mem_mib,omitempty"`
	// MemoryOverheadMiB はホストメモリ許容オーバーヘッド。
	MemoryOverheadMiB int `json:"memory_overhead_mib,omitempty"`
	// NftBin は nft コマンドの場所。空なら PATH から探す。
	NftBin string `json:"nft_bin,omitempty"`
	// QemuArgv は子 netns 内で実行する qemu のコマンドライン。
	QemuArgv []string `json:"qemu_argv"`
}

// Launcher は host 側から見たランチャプロセス。
type Launcher struct {
	spec  Spec
	cmd   *exec.Cmd
	stdin io.WriteCloser
	done  chan error

	// Denied には許可外として名前解決を拒否したドメインが流れる (取りこぼしは捨てる)。
	Denied chan string
	// Blocked には透明プロキシが許可外の名前 (SNI/Host) で止めた Web 接続が流れる。
	Blocked chan string
	// TunnelBlocked には DNS トンネリング検知で遮断したドメインが流れる。
	TunnelBlocked chan string
	// DLPBlocked には DLP 検査で遮断した通信が流れる。
	DLPBlocked chan string

	mu              sync.Mutex
	seq             int
	waiters         map[int]chan struct{}
	lastGrants      []Grant
	lastRelaxations map[string]headerpolicy.HostRule
}

func (s Spec) file(name string) string { return filepath.Join(s.WorkDir, name) }

// Start はランチャを起動する。ログは WorkDir/launcher.log に出る。
func Start(spec Spec) (*Launcher, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	specPath := spec.file("netns.json")
	b, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(specPath, b, 0o600); err != nil {
		return nil, err
	}
	logf, err := os.Create(spec.file("launcher.log"))
	if err != nil {
		return nil, err
	}
	defer logf.Close()

	argv := []string{"unshare", "-Urm", self, ChildCommand, specPath}
	cgroupOpts := cgroup.Options{
		CPUQuotaPercent:   spec.CPUQuotaPercent,
		MemMiB:            spec.MemMiB,
		MemoryOverheadMiB: spec.MemoryOverheadMiB,
		TasksMax:          512,
	}
	argv = cgroup.WrapCommand(argv, cgroupOpts)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stderr = logf
	events, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	// 端末の Ctrl-C で巻き添えにならないよう別プロセスグループにし、後始末は親が握る。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	l := &Launcher{
		spec: spec, cmd: cmd, stdin: stdin, done: make(chan error, 1),
		Denied:          make(chan string, 64),
		Blocked:         make(chan string, 64),
		TunnelBlocked:   make(chan string, 64),
		DLPBlocked:      make(chan string, 64),
		waiters:         map[int]chan struct{}{},
		lastRelaxations: map[string]headerpolicy.HostRule{},
	}
	evDone := make(chan struct{})
	go func() {
		defer close(evDone)
		dec := json.NewDecoder(events)
		for {
			var ev Event
			if err := dec.Decode(&ev); err != nil {
				return
			}
			l.handleEvent(ev)
		}
	}()
	go func() {
		<-evDone
		l.done <- cmd.Wait()
	}()
	return l, nil
}

func (l *Launcher) handleEvent(ev Event) {
	if ev.Applied != 0 {
		l.mu.Lock()
		if ch, ok := l.waiters[ev.Applied]; ok {
			close(ch)
			delete(l.waiters, ev.Applied)
		}
		l.mu.Unlock()
	}
	if ev.Denied != "" {
		select {
		case l.Denied <- ev.Denied:
		default:
		}
	}
	if ev.Blocked != "" {
		select {
		case l.Blocked <- ev.Blocked:
		default:
		}
	}
	if ev.TunnelBlocked != "" {
		select {
		case l.TunnelBlocked <- ev.TunnelBlocked:
		default:
		}
	}
	if ev.DLPBlocked != "" {
		select {
		case l.DLPBlocked <- ev.DLPBlocked:
		default:
		}
	}
}

func (l *Launcher) sendControl(gs []Grant, relax map[string]headerpolicy.HostRule) error {
	l.mu.Lock()
	l.seq++
	seq := l.seq
	ch := make(chan struct{})
	l.waiters[seq] = ch
	b, err := json.Marshal(control{Seq: seq, Grants: gs, Relaxations: relax})
	if err == nil {
		_, err = l.stdin.Write(append(b, '\n'))
	}
	l.mu.Unlock()
	if err != nil {
		return fmt.Errorf("ランチャへの送信に失敗: %w", err)
	}
	select {
	case <-ch:
		return nil
	case <-time.After(10 * time.Second):
		return fmt.Errorf("ランチャが許可の反映に応答しない")
	}
}

// SetGrants は許可の一覧を丸ごと差し替え、nft に反映されるまで待つ。
func (l *Launcher) SetGrants(gs []Grant) error {
	l.mu.Lock()
	l.lastGrants = gs
	relax := l.lastRelaxations
	l.mu.Unlock()
	return l.sendControl(gs, relax)
}

// SetRelaxations は動的緩和ルールを差し替え、プロキシに反映されるまで待つ。
func (l *Launcher) SetRelaxations(rules map[string]headerpolicy.HostRule) error {
	l.mu.Lock()
	l.lastRelaxations = rules
	gs := l.lastGrants
	l.mu.Unlock()
	return l.sendControl(gs, rules)
}

// Failed はランチャが既に終了していればその理由を返す。
func (l *Launcher) Failed() error {
	select {
	case err := <-l.done:
		l.done <- err
		return fmt.Errorf("VM ランチャが終了した (%v)。ログ: %s", err, l.spec.file("launcher.log"))
	default:
		return nil
	}
}

// WaitReady は qemu が起動するまで待つ。
func (l *Launcher) WaitReady(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(l.spec.file("ready")); err == nil {
			return nil
		}
		if err := l.Failed(); err != nil {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("VM ランチャが %s 以内に準備できなかった。ログ: %s", timeout, l.spec.file("launcher.log"))
}

// Stop はランチャに終了を伝え (stdin を閉じる)、qemu ごと止める。
func (l *Launcher) Stop() {
	l.mu.Lock()
	l.stdin.Close()
	l.mu.Unlock()
	select {
	case <-l.done:
		return
	case <-time.After(15 * time.Second):
	}
	// 応答しなければプロセスグループごと殺す。子は Pdeathsig で道連れになる。
	_ = syscall.Kill(-l.cmd.Process.Pid, syscall.SIGKILL)
	<-l.done
}
