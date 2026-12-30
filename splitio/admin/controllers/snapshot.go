package controllers

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-toolkit/v5/logging"
	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	"github.com/splitio/split-synchronizer/v5/splitio/common/storage"
)

type snapshotScratch interface {
	io.WriteCloser
	Name() string
}

var newSnapshotScratch = func() (snapshotScratch, error) {
	return os.CreateTemp("", "split-sync-cell-*.snapshot")
}

var snapshotExportGate atomic.Bool

func acquireSnapshotExport() bool {
	return snapshotExportGate.CompareAndSwap(false, true)
}

func rejectSnapshotOverlap(ctx *gin.Context) {
	ctx.Writer.Header().Set("Retry-After", "1")
	ctx.AbortWithStatus(http.StatusTooManyRequests)
}

// SnapshotController bundles endpoints associated to snapshot management
type SnapshotController struct {
	logger                logging.LoggerInterface
	db                    storage.Snapshotter
	hash                  string
	flagSpecVersion       string
	flagSets              []string
	cellSnapshotProvider  adminCommon.CellSnapshotProvider
	cellSnapshotReference func(*gin.Context) string
}

// NewSnapshotController constructs a new snapshot controller.
// flagSpecVersion is written into snapshot metadata as the spec the exported data was fetched with.
// flagSets is the flag sets filter used to compute the content id when db supports it.
func NewSnapshotController(logger logging.LoggerInterface, db storage.Snapshotter, hash string, flagSpecVersion string, flagSets []string) *SnapshotController {
	return &SnapshotController{logger: logger, db: db, hash: hash, flagSpecVersion: flagSpecVersion, flagSets: flagSets}
}

// WithCellSnapshotProvider adds selected-cell exports without changing the legacy constructor.
func (c *SnapshotController) WithCellSnapshotProvider(provider adminCommon.CellSnapshotProvider, reference func(*gin.Context) string) *SnapshotController {
	c.cellSnapshotProvider = provider
	c.cellSnapshotReference = reference
	return c
}

// Register mounts the legacy endpoint only when a legacy database exists.
func (c *SnapshotController) Register(router gin.IRouter) {
	if c.db != nil {
		router.GET("/snapshot", c.downloadSnapshot)
	}
}

// RegisterCellSnapshots mounts selected-cell exports on their separately authenticated route group.
func (c *SnapshotController) RegisterCellSnapshots(router gin.IRouter) {
	if c.cellSnapshotProvider != nil && c.cellSnapshotReference != nil {
		router.GET("/:cell/snapshot", c.downloadCellSnapshot)
	}
}

func (c *SnapshotController) rawSnapshot(db storage.Snapshotter, flagSpecVersion string, flagSets []string) ([]byte, string, error) {
	var b []byte
	var contentID string
	var err error
	if ci, ok := db.(storage.ContentIdentifiedSnapshotter); ok {
		b, contentID, err = ci.GetRawSnapshotWithContentID(flagSpecVersion, flagSets)
		if err != nil {
			c.logger.Warning("content id unavailable, serving snapshot without X-Snapshot-Content-Id header")
			contentID = ""
			b, err = db.GetRawSnapshot()
		}
	} else {
		b, err = db.GetRawSnapshot()
	}
	return b, contentID, err
}

func (c *SnapshotController) downloadSnapshot(ctx *gin.Context) {
	if !acquireSnapshotExport() {
		rejectSnapshotOverlap(ctx)
		return
	}
	defer snapshotExportGate.Store(false)

	// curl http://localhost:3010/admin/proxy/snapshot --output split.proxy.0001.snapshot.gz
	snapshotName := fmt.Sprintf("split.proxy.%d.snapshot", time.Now().UnixNano())
	b, contentID, err := c.rawSnapshot(c.db, c.flagSpecVersion, c.flagSets)
	if err != nil {
		c.logger.Error("error getting contents from db to build snapshot: ", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "error reading data"})
		return
	}

	s, err := snapshot.New(snapshot.Metadata{
		Version:         1,
		Storage:         snapshot.StorageBoltDB,
		Hash:            c.hash,
		Checksum:        snapshot.PayloadChecksum(b),
		FlagSpecVersion: c.flagSpecVersion,
	}, b)
	if err != nil {
		c.logger.Error("error building snapshot: ", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "error building snapshot"})
		return
	}

	encodedSnap, err := s.Encode()
	if err != nil {
		c.logger.Error("error encoding snapshot: ", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "error encoding snapshot"})
		return
	}

	ctx.Writer.Header().Set("Content-Type", "application/octet-stream")
	ctx.Writer.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, snapshotName))
	ctx.Writer.Header().Set("Content-Length", strconv.Itoa(len(encodedSnap)))
	if contentID != "" {
		ctx.Writer.Header().Set("X-Snapshot-Content-Id", contentID)
	}
	ctx.Writer.Write(encodedSnap)
}

func (c *SnapshotController) cellSnapshotError(ctx *gin.Context, message string) {
	// Only the fixed reason is logged: an error text may carry paths or credentials.
	c.logger.Error(fmt.Sprintf("cell %q snapshot export failed: %s", ctx.Param("cell"), message))
	ctx.JSON(http.StatusInternalServerError, gin.H{"error": message})
}

func (c *SnapshotController) downloadCellSnapshot(ctx *gin.Context) {
	authenticatedCell := c.cellSnapshotReference(ctx)
	if authenticatedCell == "" || authenticatedCell != ctx.Param("cell") {
		ctx.AbortWithStatus(http.StatusForbidden)
		return
	}
	if !acquireSnapshotExport() {
		rejectSnapshotOverlap(ctx)
		return
	}
	defer snapshotExportGate.Store(false)

	source, err := c.cellSnapshotProvider.CellSnapshot(ctx.Request.Context(), authenticatedCell)
	released := false
	release := func() error {
		if released || source.Release == nil {
			return nil
		}
		released = true
		return source.Release()
	}
	defer func() { _ = release() }()
	if err != nil {
		c.cellSnapshotError(ctx, "error reading data")
		return
	}
	if source.Snapshotter == nil || source.Cell == nil || source.Release == nil {
		c.cellSnapshotError(ctx, "error reading data")
		return
	}

	b, contentID, err := c.rawSnapshot(source.Snapshotter, source.FlagSpecVersion, source.FlagSets)
	if err != nil {
		c.cellSnapshotError(ctx, "error reading data")
		return
	}
	s, err := snapshot.New(snapshot.Metadata{
		Version:         1,
		Storage:         snapshot.StorageBoltDB,
		Hash:            source.Hash,
		Checksum:        snapshot.PayloadChecksum(b),
		FlagSpecVersion: source.FlagSpecVersion,
		Cell:            source.Cell,
	}, b)
	if err != nil {
		c.cellSnapshotError(ctx, "error building snapshot")
		return
	}
	encodedSnap, err := s.Encode()
	if err != nil {
		c.cellSnapshotError(ctx, "error encoding snapshot")
		return
	}

	scratch, err := newSnapshotScratch()
	if err != nil {
		c.cellSnapshotError(ctx, "error writing snapshot")
		return
	}
	scratchName := scratch.Name()
	defer os.Remove(scratchName)
	written, writeErr := scratch.Write(encodedSnap)
	if writeErr == nil && written != len(encodedSnap) {
		writeErr = io.ErrShortWrite
	}
	if writeErr != nil {
		_ = scratch.Close()
		c.cellSnapshotError(ctx, "error writing snapshot")
		return
	}
	if err := scratch.Close(); err != nil {
		c.cellSnapshotError(ctx, "error writing snapshot")
		return
	}
	if err := release(); err != nil {
		c.cellSnapshotError(ctx, "error releasing snapshot")
		return
	}

	file, err := os.Open(scratchName) //nolint:gosec // our own temporary file
	if err != nil {
		c.cellSnapshotError(ctx, "error reading snapshot")
		return
	}
	defer file.Close()

	snapshotName := fmt.Sprintf("split.proxy.%d.snapshot", time.Now().UnixNano())
	ctx.Writer.Header().Set("Content-Type", "application/octet-stream")
	ctx.Writer.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, snapshotName))
	ctx.Writer.Header().Set("Content-Length", strconv.Itoa(len(encodedSnap)))
	if contentID != "" {
		ctx.Writer.Header().Set("X-Snapshot-Content-Id", contentID)
	}
	_, _ = io.Copy(ctx.Writer, file)
}
