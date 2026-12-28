package history

import (
	"testing"
	"time"

	"watchdog.onebusaway.org/internal/db"
)

func TestStaticVersion_KeptUntilDatabaseConnects(t *testing.T) {
	pool := newMigratedPool(t)
	ref := &db.PoolRef{}
	h := NewHistoryService(ref, discardLogger(), "test-build", nil)
	publication := testPublication("feed-v1", time.Now().UTC())
	h.StaticVersionObserver()(publication)

	ref.Store(pool)
	h.RetryStaticVersion(ctx, publication.Server)

	if _, ok := h.CurrentStaticVersion(publication.Server.ServerKey()); !ok {
		t.Fatal("the publication made before the connection was not recorded")
	}
}

func TestStaticVersion_DroppedWhenDatabaseAbandoned(t *testing.T) {
	h := NewHistoryService(&db.PoolRef{}, discardLogger(), "test-build", nil)
	publication := testPublication("feed-v1", time.Now().UTC())
	h.StaticVersionObserver()(publication)
	if _, ok := h.pendingStatic.get(publication.Server.ServerKey()); !ok {
		t.Fatal("the publication was not kept while awaiting the database")
	}

	h.AbandonDatabase()
	h.StaticVersionObserver()(publication)
	if _, ok := h.pendingStatic.get(publication.Server.ServerKey()); ok {
		t.Fatal("a publication is still kept after giving up")
	}
}
