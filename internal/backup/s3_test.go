package backup

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const listPage1 = `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>oba-sidecar-backups</Name>
  <Prefix>sidecar/0000/</Prefix>
  <KeyCount>2</KeyCount>
  <MaxKeys>1000</MaxKeys>
  <IsTruncated>true</IsTruncated>
  <NextContinuationToken>page-2</NextContinuationToken>
  <Contents>
    <Key>sidecar/0000/000000000000000e-000000000000000e.ltx</Key>
    <LastModified>2026-11-30T12:00:00.000Z</LastModified>
    <Size>4096</Size>
  </Contents>
  <Contents>
    <Key>sidecar/0000/000000000000000f-000000000000000f.ltx</Key>
    <LastModified>2026-11-30T12:00:05.000Z</LastModified>
    <Size>4096</Size>
  </Contents>
</ListBucketResult>`

const listPage2 = `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>oba-sidecar-backups</Name>
  <Prefix>sidecar/0000/</Prefix>
  <KeyCount>1</KeyCount>
  <MaxKeys>1000</MaxKeys>
  <IsTruncated>false</IsTruncated>
  <Contents>
    <Key>sidecar/0000/0000000000000010-0000000000000010.ltx</Key>
    <LastModified>2026-11-30T12:00:09.000Z</LastModified>
    <Size>4096</Size>
  </Contents>
</ListBucketResult>`

const accessDenied = `<?xml version="1.0" encoding="UTF-8"?>
<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`

// TestS3ListerAgainstListObjectsV2 drives the real aws-sdk-go-v2 client
// against an httptest server speaking ListObjectsV2 XML, so the request shape
// (path-style bucket, list-type=2, prefix, continuation token, signing) and
// the response parsing are both exercised.
func TestS3ListerAgainstListObjectsV2(t *testing.T) {
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r)
		w.Header().Set("Content-Type", "application/xml")
		if r.URL.Query().Get("continuation-token") == "page-2" {
			_, _ = w.Write([]byte(listPage2))
			return
		}
		_, _ = w.Write([]byte(listPage1))
	}))
	defer srv.Close()

	cfg := Config{
		Bucket:          "oba-sidecar-backups",
		Prefix:          "sidecar",
		Endpoint:        srv.URL,
		Region:          "auto",
		AccessKeyID:     "test-id",
		SecretAccessKey: "test-secret",
	}
	lister := NewS3Lister(cfg, srv.Client())

	got, err := findNewest(context.Background(), lister, cfg.level0Prefix(), 5)
	if err != nil {
		t.Fatalf("findNewest: %v", err)
	}
	want := time.Date(2026, 11, 30, 12, 0, 9, 0, time.UTC)
	if !got.Found || !got.Newest.Equal(want) || got.Objects != 3 || got.Pages != 2 {
		t.Errorf("got %+v, want newest %v over 3 objects in 2 pages", got, want)
	}

	if len(seen) != 2 {
		t.Fatalf("server saw %d requests, want 2", len(seen))
	}
	first := seen[0]
	if first.Method != http.MethodGet {
		t.Errorf("method = %s, want GET", first.Method)
	}
	if first.URL.Path != "/oba-sidecar-backups" && first.URL.Path != "/oba-sidecar-backups/" {
		t.Errorf("path = %q, want path-style bucket", first.URL.Path)
	}
	q := first.URL.Query()
	if q.Get("list-type") != "2" || q.Get("prefix") != "sidecar/0000/" {
		t.Errorf("query = %v, want list-type=2 and the level-0 prefix", q)
	}
	if q.Get("max-keys") != "1000" {
		t.Errorf("max-keys = %q, want 1000", q.Get("max-keys"))
	}
	if auth := first.Header.Get("Authorization"); !strings.Contains(auth, "Credential=test-id/") || !strings.Contains(auth, "/auto/s3/") {
		t.Errorf("Authorization = %q, want SigV4 with the access key and region auto", auth)
	}
	if seen[1].URL.Query().Get("continuation-token") != "page-2" {
		t.Errorf("second request did not send the continuation token: %v", seen[1].URL.Query())
	}
}

func TestS3ListerReturnsErrorOnAccessDenied(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(accessDenied))
	}))
	defer srv.Close()

	cfg := Config{Bucket: "b", Prefix: "sidecar", Endpoint: srv.URL, Region: "auto", AccessKeyID: "id", SecretAccessKey: "secret"}
	_, err := NewS3Lister(cfg, srv.Client()).ListPage(context.Background(), cfg.level0Prefix(), "")
	if err == nil {
		t.Fatal("expected an error for a 403 response")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("error leaked the secret: %v", err)
	}
}
