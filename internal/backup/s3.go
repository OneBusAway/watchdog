package backup

import (
	"context"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// S3Lister lists objects over the S3 ListObjectsV2 API. It works against any
// S3-compatible endpoint; for Cloudflare R2 use
// https://<account id>.r2.cloudflarestorage.com with region "auto".
type S3Lister struct {
	client *s3.Client
	bucket string
}

// NewS3Lister builds a path-style, statically credentialed S3 client for cfg.
// httpClient may be nil, in which case a client with a request timeout is used.
func NewS3Lister(cfg Config, httpClient *http.Client) *S3Lister {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: checkTimeout}
	}
	creds := aws.Credentials{
		AccessKeyID:     cfg.AccessKeyID,
		SecretAccessKey: cfg.SecretAccessKey,
		Source:          "watchdog sidecar backup config",
	}
	client := s3.New(s3.Options{
		Region:       cfg.Region,
		BaseEndpoint: aws.String(cfg.Endpoint),
		UsePathStyle: true,
		HTTPClient:   httpClient,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return creds, nil
		}),
	})
	return &S3Lister{client: client, bucket: cfg.Bucket}
}

// ListPage implements Lister.
func (l *S3Lister) ListPage(ctx context.Context, prefix, token string) (Page, error) {
	in := &s3.ListObjectsV2Input{
		Bucket:  aws.String(l.bucket),
		Prefix:  aws.String(prefix),
		MaxKeys: aws.Int32(pageSize),
	}
	if token != "" {
		in.ContinuationToken = aws.String(token)
	}
	out, err := l.client.ListObjectsV2(ctx, in)
	if err != nil {
		return Page{}, err
	}

	page := Page{Objects: make([]Object, 0, len(out.Contents))}
	for _, obj := range out.Contents {
		var modified time.Time
		if obj.LastModified != nil {
			modified = *obj.LastModified
		}
		page.Objects = append(page.Objects, Object{Key: aws.ToString(obj.Key), LastModified: modified})
	}
	if aws.ToBool(out.IsTruncated) {
		page.NextContinuationToken = aws.ToString(out.NextContinuationToken)
	}
	return page, nil
}
