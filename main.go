package main

import (
	"context"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"gorm.io/gorm"
)

func main() {
	// The bot re-runs its own binary as the media sandbox helper for every
	// ffprobe/ffmpeg run (sandbox_linux.go). That run must never reach the
	// bot's startup: no config, no logs, no database.
	if len(os.Args) > 1 && os.Args[1] == mediaSandboxArg {
		os.Exit(runMediaSandbox(os.Args[2:]))
	}

	initLoggers()
	// Before the bot makes or opens anything: its files its user's alone,
	// and its process not dumpable (harden_linux.go).
	if err := hardenProcess(); err != nil {
		ErrorLogger.Printf("Warning: %v; the bot's /proc/<pid> files stay readable by its user", err)
	}

	InfoLogger.Println("Starting Telegram Bot Application")

	db, err := initDB()
	if err != nil {
		ErrorLogger.Fatalf("Error initializing database: %v", err)
	}

	configs, notRun, err := loadConfigDir("config")
	if err != nil {
		ErrorLogger.Fatalf("Error loading configurations: %v", err)
	}
	shared := newProcessBots(configs, notRun)

	var wg sync.WaitGroup
	var shutdownAt shutdownDeadline

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	for _, config := range configs {
		wg.Add(1)
		go func(cfg BotConfig) {
			defer wg.Done()

			bot, err := shared.newBot(db, cfg, RealClock{}, nil)
			if err != nil {
				ErrorLogger.Printf("Error creating bot %s: %v", cfg.ID, err)
				return
			}
			go bot.Start(ctx)

			<-ctx.Done()
			// A video job's download is removed (scoped Task 5 r2 F1), a
			// turn cut short still removes its status message, and the
			// background jobs stop at the run they are in (scoped H-B1 M8):
			// all within one deadline, and every bot waits from the same
			// moment, so the exit waits shutdownGrace at most.
			bot.stop(shutdownAt.deadline())

			InfoLogger.Printf("Bot %s stopped", cfg.ID)
		}(config)
	}

	wg.Wait()
	// Nothing runs on the database now: closing it checkpoints its log and
	// removes it (E5).
	closeDB(db)

	InfoLogger.Println("All bots have stopped. Exiting application.")
}

// processBots is what the bots of one process share: the sweep of the
// bots of the database no config here runs, which one of those that run
// takes on (scoped H-B1 M7), the registry of the Business connections
// every one of them serves, so that no two of them answer each other's
// businesses (L6), and what is known per model of its taking a
// role:"system" message (systemProofs), so that a model is proven, sent a
// canary or switched once for the process, whichever bot's call it was.
type processBots struct {
	orphans *orphanSweep
	peers   *peerRegistry
	proofs  *systemProofs
}

// newProcessBots is what the bots of a process running configs share, with
// the configs it found and does not run.
func newProcessBots(configs []BotConfig, notRun configsNotRun) processBots {
	return processBots{orphans: newOrphanSweep(configs, notRun), peers: newPeerRegistry(), proofs: newSystemProofs()}
}

// newBot is the bot of cfg (NewBot), sharing what the process's bots share.
// One that fails to start is not retried: the steward sweeps its videos as
// those of a bot not run here (startFailed).
func (p processBots) newBot(db *gorm.DB, cfg BotConfig, clock Clock, tgClient TelegramClient) (*Bot, error) {
	bot, err := NewBot(db, cfg, clock, tgClient)
	if err != nil {
		p.orphans.startFailed(cfg.ID)
		return nil, err
	}
	bot.orphans, bot.peers, bot.proofs = p.orphans, p.peers, p.proofs
	return bot, nil
}
