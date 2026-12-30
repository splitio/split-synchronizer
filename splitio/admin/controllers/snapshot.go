package controllers

import (
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	"github.com/splitio/split-synchronizer/v5/splitio/common/storage"
)

const snapshotExportErrorKey = "error"

// SnapshotExportGuard reports whether an active restore cap must refuse snapshot export.
type SnapshotExportGuard func() bool

// SnapshotController bundles endpoints associated to snapshot management
type SnapshotController struct {
	logger          logging.LoggerInterface
	db              storage.Snapshotter
	hash            string
	flagSpecVersion string
	flagSets        []string
	exportGuard     SnapshotExportGuard
}

// NewSnapshotController constructs a new snapshot controller.
// flagSpecVersion is written into snapshot metadata as the spec the exported data was fetched with.
// flagSets is the flag sets filter used to compute the content id when db supports it.
// The first export guard is required; pass nil to allow unguarded export intentionally.
// Multiple export guards are OR-composed in argument order, skipping nil guards.
func NewSnapshotController(logger logging.LoggerInterface, db storage.Snapshotter, hash string, flagSpecVersion string, flagSets []string, guard SnapshotExportGuard, additionalGuards ...SnapshotExportGuard) *SnapshotController {
	if len(additionalGuards) > 0 {
		guards := append([]SnapshotExportGuard{guard}, additionalGuards...)
		guard = func() bool {
			for _, candidate := range guards {
				if candidate != nil && candidate() {
					return true
				}
			}
			return false
		}
	}
	return &SnapshotController{logger: logger, db: db, hash: hash, flagSpecVersion: flagSpecVersion, flagSets: flagSets, exportGuard: guard}
}

// Register mounts the endpoints int he provided router
func (c *SnapshotController) Register(router gin.IRouter) {
	router.GET("/snapshot", c.downloadSnapshot)
}

func refuseSnapshotExport(ctx *gin.Context) {
	ctx.JSON(http.StatusServiceUnavailable, gin.H{snapshotExportErrorKey: "snapshot export is temporarily unavailable"})
}

func (c *SnapshotController) downloadSnapshot(ctx *gin.Context) {
	if c.exportGuard != nil && c.exportGuard() {
		refuseSnapshotExport(ctx)
		return
	}
	// curl http://localhost:3010/admin/proxy/snapshot --output split.proxy.0001.snapshot.gz
	snapshotName := fmt.Sprintf("split.proxy.%d.snapshot", time.Now().UnixNano())
	var b []byte
	var contentID string
	var err error
	if ci, ok := c.db.(storage.ContentIdentifiedSnapshotter); ok {
		b, contentID, err = ci.GetRawSnapshotWithContentID(c.flagSpecVersion, c.flagSets)
		if err != nil {
			c.logger.Warning("content id unavailable, serving snapshot without X-Snapshot-Content-Id header: ", err)
			contentID = ""
			b, err = c.db.GetRawSnapshot()
		}
	} else {
		b, err = c.db.GetRawSnapshot()
	}
	if err != nil {
		c.logger.Error("error getting contents from db to build snapshot: ", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "error reading data"})
		return
	}

	// A restore cap can appear between the first check and the read above: check again so those bytes are never served.
	if c.exportGuard != nil && c.exportGuard() {
		refuseSnapshotExport(ctx)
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
