package history

import (
	"testing"
	"time"
)

func TestStaticVersion_KeptUntilDatabaseConnects(t *testing.T) {
	pool := newMigratedPool(t)
	h := NewHistoryService(nil, discardLogger(), "test-build", nil)
	h.AwaitDatabase()
	publication := testPublication("feed-v1", time.Now().UTC())
	h.StaticVersionObserver()(publication)

	h.ConnectDatabase(pool)
	h.RetryStaticVersion(ctx, publication.Server)

	if _, ok := h.CurrentStaticVersion(publication.Server.ServerKey()); !ok {
		t.Fatal("the publication made before the connection was not recorded")
	}
}

func TestStaticVersion_DroppedWhenDatabaseAbandoned(t *testing.T) {
	h := NewHistoryService(nil, discardLogger(), "test-build", nil)
	h.AwaitDatabase()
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
