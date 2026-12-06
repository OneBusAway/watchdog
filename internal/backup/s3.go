package backup

import (
	"context"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// s3Lister lists objects over the S3 ListObjectsV2 API. It works against any
// S3-compatible endpoint; for Cloudflare R2 use
// https://<account id>.r2.cloudflarestorage.com with region "auto".
type s3Lister struct {
	client *s3.Client
	bucket string
}

// newS3Lister builds a path-style, statically credentialed S3 client for cfg
// that sends its requests through httpClient.
func newS3Lister(cfg Config, httpClient *http.Client) *s3Lister {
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
	return &s3Lister{client: client, bucket: cfg.Bucket}
}

// listPage implements lister.
func (l *s3Lister) listPage(ctx context.Context, prefix, token string) (page, error) {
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
		return page{}, err
	}

	p := page{modified: make([]time.Time, 0, len(out.Contents))}
	for _, obj := range out.Contents {
		p.modified = append(p.modified, aws.ToTime(obj.LastModified))
	}
	if aws.ToBool(out.IsTruncated) {
		p.nextToken = aws.ToString(out.NextContinuationToken)
	}
	return p, nil
}
