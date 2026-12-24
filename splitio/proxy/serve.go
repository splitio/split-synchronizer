package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"

	"github.com/splitio/split-synchronizer/v5/splitio/common"
)

// serverSpec describes a listener started by serveUntilShutdown.
type serverSpec struct {
	name     string
	addr     string
	start    func() error
	exitCode int
}

type proxyShutdownServer interface {
	Shutdown(context.Context) error
}

type deferredFlushQueue interface {
	Flush(context.Context)
}

func serverAddr(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func proxyShutdown(ctx context.Context, sdk, admin proxyShutdownServer, queues ...deferredFlushQueue) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = sdk.Shutdown(ctx)
	}()
	go func() {
		defer wg.Done()
		_ = admin.Shutdown(ctx)
	}()
	wg.Wait()
	for _, queue := range queues {
		queue.Flush(ctx)
	}
}

func serveUntilShutdown(block func(), servers ...serverSpec) error {
	failures := make(chan error, len(servers))
	for _, s := range servers {
		go func(s serverSpec) {
			err := s.start()
			if err == nil || errors.Is(err, http.ErrServerClosed) {
				return
			}
			failures <- common.NewInitError(fmt.Errorf("%s failed on %s: %w", s.name, s.addr, err), s.exitCode)
		}(s)
	}

	done := make(chan struct{})
	go func() {
		block()
		close(done)
	}()

	select {
	case err := <-failures:
		return err
	case <-done:
		return nil
	}
}
