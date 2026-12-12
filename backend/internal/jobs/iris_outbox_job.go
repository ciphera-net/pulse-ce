//go:build !community

package jobs

import (
	"context"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/iris"
)

// StartIrisOutboxDrainer drains the outbox to Iris (outbox_drain.go). Cloud only: the Community Edition drains to its
// own sender with StartOutboxDrainer.
func StartIrisOutboxDrainer(ctx context.Context, db *database.Client, client *iris.Client, lock *distributed.Lock) {
	StartOutboxDrainer(ctx, db, client, lock)
}
