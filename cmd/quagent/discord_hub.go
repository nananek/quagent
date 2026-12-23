package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/nananek/quagent/internal/config"
	"github.com/nananek/quagent/internal/notify"
	"github.com/nananek/quagent/internal/notifyhub"
	"github.com/nananek/quagent/internal/paths"
)

// cmdDiscordHub は Discord Bot のトークンと Gateway 接続を 1 つだけ持つ常駐
// プロセスを起動する。各 run はこのプロセスへ Unix domain socket で承認依頼を
// 送り、Bot トークンは run や VM には渡らない。
func cmdDiscordHub(args []string) error {
	fs := flag.NewFlagSet("discord-hub", flag.ExitOnError)
	socket := fs.String("socket", "", "run からの登録・承認依頼を待ち受ける Unix socket (既定: config の state ディレクトリ)")
	_ = fs.Parse(args)

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.Discord == nil || !cfg.Discord.Configured() {
		return fmt.Errorf("discord は未設定。%s の discord を設定してから起動してください", config.Path())
	}
	token, err := cfg.Discord.BotToken()
	if err != nil {
		return err
	}
	bot, err := notify.NewBot(notify.BotConfig{
		Token:     token,
		ChannelID: cfg.Discord.ChannelIDResolved(),
		BaseURL:   cfg.Discord.BaseURLResolved(),
	})
	if err != nil {
		return err
	}
	sock := strings.TrimSpace(*socket)
	if sock == "" {
		sock = paths.DiscordHubSocket()
	}
	srv, err := notifyhub.New(notifyhub.Config{
		Socket:         sock,
		Bot:            bot,
		Logger:         func(s string) { logf("%s", s) },
		RequestTimeout: cfg.Approval.DecisionTimeoutResolved(),
		SplitLongCards: cfg.Discord.SplitLongCards,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := srv.Start(ctx); err != nil {
		return err
	}
	defer srv.Close()
	logf("Discord hub を起動: socket=%s (channel=%s, api=%s)",
		sock, cfg.Discord.ChannelIDResolved(), cfg.Discord.BaseURLResolved())
	<-ctx.Done()
	logf("Discord hub を終了する")
	srv.Close()
	return nil
}
