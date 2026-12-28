package common

import (
	"context"
	"errors"
	"os"
	"os/signal"
	stdsync "sync"
	"syscall"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/common/impressionlistener"
	"github.com/splitio/split-synchronizer/v5/splitio/log"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services"

	"github.com/splitio/go-split-commons/v10/synchronizer"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/go-toolkit/v5/sync"
)

// ErrShutdownAlreadyRegistered is returned when trying to register the shutdown handler more than once
var ErrShutdownAlreadyRegistered = errors.New("shutdown handler already scheduled")

// Runtime defines the interface
type Runtime interface {
	Uptime() time.Duration
	Shutdown()
	Kill()
}

// RuntimeImpl provides an implementation for the Runtime interface
type RuntimeImpl struct {
	proxy              bool
	startup            time.Time
	shutdownRegistered *sync.AtomicBool
	logger             logging.LoggerInterface
	dashboardTitle     string
	slackWriter        *log.SlackWriter
	syncManager        synchronizer.Manager
	impListener        impressionlistener.ImpressionBulkListener
	blocker            chan struct{}
	osSignals          chan os.Signal
	appMonitor         application.MonitorIterface
	servicesMonitor    services.MonitorIterface
	shutdownOnce       stdsync.Once
	shutdownTimeout    time.Duration
	shutdownIntake     func(context.Context) error
	shutdownDrain      func(context.Context) error
}

// NewRuntime constructs a RuntimeImpl object
func NewRuntime(
	proxy bool,
	syncManager synchronizer.Manager,
	logger logging.LoggerInterface,
	dashboardTitle string,
	listener impressionlistener.ImpressionBulkListener,
	slackWriter *log.SlackWriter,
	appMonitor application.MonitorIterface,
	servicesMonitor services.MonitorIterface,
) *RuntimeImpl {
	return &RuntimeImpl{
		proxy:              proxy,
		startup:            time.Now(),
		logger:             logger,
		dashboardTitle:     dashboardTitle,
		slackWriter:        slackWriter,
		syncManager:        syncManager,
		impListener:        listener,
		blocker:            make(chan struct{}),
		shutdownRegistered: sync.NewAtomicBool(false),
		osSignals:          make(chan os.Signal, 1),
		appMonitor:         appMonitor,
		servicesMonitor:    servicesMonitor,
		shutdownTimeout:    30 * time.Second,
	}
}

// RegisterShutdownHandler installs a shutdown handler that will be triggered when a SIGTERM/SIGQUIT/SIGINT is received
func (r *RuntimeImpl) RegisterShutdownHandler() error {
	if !r.shutdownRegistered.TestAndSet() {
		return ErrShutdownAlreadyRegistered
	}

	signal.Notify(r.osSignals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	go func() {
		s := <-r.osSignals
		if s == syscall.SIGKILL {
			os.Exit(0)
		}
		r.Shutdown()
	}()

	return nil
}

// Uptime returns how long the sync has been running
func (r *RuntimeImpl) Uptime() time.Duration {
	return time.Now().Sub(r.startup)
}

// RegisterShutdownHooks installs context-aware intake and terminal-drain hooks before serving starts.
// Hooks must honor the supplied context. Terminal drain runs even after expiry so residual accounting is emitted.
func (r *RuntimeImpl) RegisterShutdownHooks(intake, drain func(context.Context) error) {
	r.shutdownIntake = intake
	r.shutdownDrain = drain
}

func runLegacyShutdownStep(ctx context.Context, step func()) {
	if step == nil || ctx.Err() != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		step()
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// Shutdown stops intake, waits for requests and drains work under one absolute deadline.
func (r *RuntimeImpl) Shutdown() {
	r.shutdownOnce.Do(func() {
		defer close(r.blocker)
		r.logger.Info("\n\n * Starting graceful shutdown")
		r.logger.Info(" * Waiting goroutines stop")
		ctx, cancel := context.WithTimeout(context.Background(), r.shutdownTimeout)
		defer cancel()
		if r.shutdownIntake != nil {
			_ = r.shutdownIntake(ctx)
		}
		if r.slackWriter != nil {
			runLegacyShutdownStep(ctx, func() {
				message, attachments := buildSlackShutdownMessage(r.dashboardTitle, false)
				r.slackWriter.PostNow(message, attachments)
			})
		}
		if r.syncManager != nil {
			runLegacyShutdownStep(ctx, r.syncManager.Stop)
		}
		if r.impListener != nil {
			runLegacyShutdownStep(ctx, func() { _ = r.impListener.Stop(true) })
		}
		if r.shutdownDrain != nil {
			_ = r.shutdownDrain(ctx)
		}
		if r.appMonitor != nil {
			runLegacyShutdownStep(ctx, r.appMonitor.Stop)
		}
		if r.servicesMonitor != nil {
			runLegacyShutdownStep(ctx, r.servicesMonitor.Stop)
		}
		if ctx.Err() != nil {
			r.logger.Warning(" * Shutdown deadline reached; undelivered residuals were reported")
			return
		}
		r.logger.Info(" * Shutdown complete - see you soon!")
	})
}

// Block puts the current goroutine on hold until Shutdown is complete.
func (r *RuntimeImpl) Block() {
	<-r.blocker
}

// Kill sends a SIGKILL and aborts the app immediately
func (r *RuntimeImpl) Kill() {
	r.osSignals <- syscall.SIGKILL
}

func buildSlackShutdownMessage(title string, kill bool) ([]byte, []log.SlackMessageAttachment) {
	var color string
	var message string
	if kill {
		color = "danger"
		message = "*[KILL]* Force shutdown signal sent - see you soon!"
	} else {
		color = "good"
		message = "*[Important]* Shutting down split-sync - see you soon!"
	}

	var attach []log.SlackMessageAttachment
	if title != "" {
		attach = []log.SlackMessageAttachment{log.SlackMessageAttachment{
			Fallback: "Shutting Split-Sync down",
			Color:    color,
			Fields: []log.SlackMessageAttachmentFields{{
				Title: title,
				Value: "Shutting it down, see you soon!",
				Short: false,
			}},
		}}
	}

	return []byte(message), attach
}
