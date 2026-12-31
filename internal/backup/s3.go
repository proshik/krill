package backup

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/proshik/krill/internal/netguard"
)

// Destination is the S3 target (mapped from the destinations row).
type Destination struct {
	Endpoint      string
	Bucket        string
	Region        string
	AccessKey     string
	SecretKey     string
	GuardOrigin   bool
	TenantStorage bool
}

// Object is one stored backup.
type Object struct {
	Key          string
	Size         int64
	LastModified time.Time
}

// clientFor builds an S3 client whose HTTP transport enforces the SSRF egress
// guard (internal/netguard): with allowPrivate=false, connections to
// private/loopback/link-local destinations (including a spoofed Endpoint) are
// refused.
func clientFor(ctx context.Context, d Destination, allowPrivate bool) (*s3.Client, error) {
	if d.GuardOrigin || d.TenantStorage {
		cl, err := originBoundS3(ctx, d, allowPrivate)
		return cl, storageError(d, err)
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion(d.Region),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(d.AccessKey, d.SecretKey, "")),
		awsconfig.WithHTTPClient(netguard.HTTPClient(allowPrivate)),
	)
	if err != nil {
		return nil, err
	}
	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		if d.Endpoint != "" {
			o.BaseEndpoint = &d.Endpoint
			o.UsePathStyle = true
		}
	}), nil
}

var (
	ErrStorageRedirect = errors.New("S3 redirect refused")
	ErrStorageAccess   = errors.New("S3 storage request failed")
)

func storageError(d Destination, err error) error {
	if !d.TenantStorage || err == nil || err == io.EOF {
		return err
	}
	for _, safe := range []error{ErrStorageRedirect, netguard.ErrBlocked, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, safe) {
			return safe
		}
	}
	return ErrStorageAccess
}

func CheckDestinationAccess(ctx context.Context, d Destination, allowPrivate bool, check func(context.Context) error) error {
	d.TenantStorage = true
	var refusal error
	err := CheckAccessGuarded(ctx, d, allowPrivate, func(ctx context.Context) error {
		refusal = check(ctx)
		return refusal
	})
	if refusal != nil {
		return refusal
	}
	return storageError(d, err)
}

type tenantStorageReader struct{ io.ReadCloser }

func (r tenantStorageReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	return n, storageError(Destination{TenantStorage: true}, err)
}

func (r tenantStorageReader) Close() error {
	return storageError(Destination{TenantStorage: true}, r.ReadCloser.Close())
}

type s3OriginClient struct {
	client *http.Client
	origin url.URL
}

func (c s3OriginClient) Do(r *http.Request) (*http.Response, error) {
	if c.client == nil || r.URL.User != nil || !strings.EqualFold(r.URL.Scheme, c.origin.Scheme) ||
		!strings.EqualFold(r.URL.Host, c.origin.Host) || (r.Host != "" && !strings.EqualFold(r.Host, c.origin.Host)) {
		return nil, errors.New("unexpected S3 request origin")
	}
	res, err := c.client.Do(r)
	if err == nil && res.StatusCode >= 300 && res.StatusCode < 400 {
		_ = res.Body.Close()
		return nil, ErrStorageRedirect
	}
	return res, err
}

func originBoundS3(ctx context.Context, d Destination, allowPrivate bool) (*s3.Client, error) {
	opt := s3.Options{Region: d.Region, Credentials: credentials.NewStaticCredentialsProvider(d.AccessKey, d.SecretKey, "")}
	if opt.Region == "" {
		opt.Region = "us-east-1"
	}
	var origin url.URL
	if d.Endpoint != "" {
		u, err := url.Parse(d.Endpoint)
		if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") ||
			u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return nil, errors.New("invalid S3 request origin")
		}
		origin = *u
		opt.BaseEndpoint, opt.UsePathStyle = &d.Endpoint, true
	} else {
		// A legacy blank endpoint could have used an ambient override. Do not
		// silently send the stored pair to the regional AWS default instead.
		if err := requireUnambiguousAWS(ctx, d.Region, d.Bucket); err != nil {
			return nil, err
		}
		resolved, err := s3.NewDefaultEndpointResolverV2().ResolveEndpoint(ctx, s3.EndpointParameters{Region: &opt.Region, Bucket: &d.Bucket})
		if err != nil || resolved.URI.Scheme != "https" || resolved.URI.Hostname() == "" {
			return nil, errors.New("invalid AWS S3 origin")
		}
		origin = resolved.URI
	}
	hc := netguard.HTTPClient(allowPrivate)
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	opt.HTTPClient = s3OriginClient{client: hc, origin: origin}
	return s3.New(opt), nil
}

func requireUnambiguousAWS(ctx context.Context, region, bucket string) error {
	if region == "" {
		return errors.New("an implicit AWS S3 origin requires an explicit region")
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion(region),
		awsconfig.WithCredentialsProvider(aws.AnonymousCredentials{}),
		awsconfig.WithSharedCredentialsFiles([]string{os.DevNull}),
		awsconfig.WithDefaultsMode(aws.DefaultsModeStandard),
		awsconfig.WithEC2IMDSClientEnableState(imds.ClientDisabled),
		awsconfig.WithHTTPClient(s3OriginClient{}),
	)
	if err != nil {
		return errors.New("could not determine the configured AWS S3 origin")
	}
	opt := s3.NewFromConfig(cfg).Options()
	if opt.BaseEndpoint != nil || opt.EndpointOptions.UseFIPSEndpoint == aws.FIPSEndpointStateEnabled ||
		opt.EndpointOptions.UseDualStackEndpoint == aws.DualStackEndpointStateEnabled ||
		(opt.UseARNRegion && strings.HasPrefix(bucket, "arn:")) {
		return errors.New("the AWS configuration overrides the S3 origin; specify a confirmed endpoint")
	}
	return nil
}

// CheckAccess verifies credentials + bucket via HeadBucket.
func CheckAccess(ctx context.Context, d Destination, allowPrivate bool) error {
	return checkAccess(ctx, d, allowPrivate)
}

type s3RequestGuard struct {
	next  s3.HTTPClient
	check func(context.Context) error
}

func (g s3RequestGuard) Do(r *http.Request) (*http.Response, error) {
	if err := g.check(r.Context()); err != nil {
		return nil, err
	}
	return g.next.Do(r)
}

func CheckAccessGuarded(ctx context.Context, d Destination, allowPrivate bool, check func(context.Context) error) error {
	return checkAccess(ctx, d, allowPrivate, func(o *s3.Options) {
		o.HTTPClient = s3RequestGuard{next: o.HTTPClient, check: check}
		o.Retryer = aws.NopRetryer{}
	})
}

func checkAccess(ctx context.Context, d Destination, allowPrivate bool, options ...func(*s3.Options)) error {
	cl, err := clientFor(ctx, d, allowPrivate)
	if err != nil {
		return err
	}
	_, err = cl.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &d.Bucket}, options...)
	return err
}

// CreateBucket creates the bucket (used in tests / first-time setup).
func CreateBucket(ctx context.Context, d Destination, allowPrivate bool) error {
	cl, err := clientFor(ctx, d, allowPrivate)
	if err != nil {
		return err
	}
	_, err = cl.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &d.Bucket})
	return err
}

func Upload(ctx context.Context, d Destination, key string, r io.Reader, allowPrivate bool) error {
	cl, err := clientFor(ctx, d, allowPrivate)
	if err != nil {
		return err
	}
	_, err = manager.NewUploader(cl).Upload(ctx, &s3.PutObjectInput{Bucket: &d.Bucket, Key: &key, Body: r})
	return storageError(d, err)
}

type createOnlyUploader struct{ *s3.Client }

func (c createOnlyUploader) CompleteMultipartUpload(ctx context.Context, input *s3.CompleteMultipartUploadInput, options ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	condition := "*"
	input.IfNoneMatch = &condition
	return c.Client.CompleteMultipartUpload(ctx, input, options...)
}

func UploadScheduleObject(ctx context.Context, d Destination, key string, r io.Reader, owner string, allowPrivate bool) error {
	cl, err := clientFor(ctx, d, allowPrivate)
	if err != nil {
		return err
	}
	condition := "*"
	input := &s3.PutObjectInput{Bucket: &d.Bucket, Key: &key, Body: r, IfNoneMatch: &condition}
	if owner != "" {
		input.Metadata = map[string]string{"krill-backup-owner": owner}
	}
	_, err = manager.NewUploader(createOnlyUploader{cl}).Upload(ctx, input)
	return storageError(d, err)
}

type OwnedScheduleObject struct {
	Key, Version string
	LastModified time.Time
}

func OwnedScheduleObjects(ctx context.Context, d Destination, scope RuntimeScope, filter func(string) bool, allowPrivate bool) ([]OwnedScheduleObject, error) {
	cl, err := clientFor(ctx, d, allowPrivate)
	if err != nil {
		return nil, err
	}
	objects, err := List(ctx, d, scope.Dir, allowPrivate)
	if err != nil {
		return nil, err
	}
	var owned []OwnedScheduleObject
	for _, o := range objects {
		key, ok := strings.CutPrefix(o.Key, scope.Dir)
		if !ok || !filter(key) {
			continue
		}
		h, err := cl.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &d.Bucket, Key: &o.Key})
		if err != nil {
			return nil, storageError(d, err)
		}
		if scope.Owner == "" || h.Metadata["krill-backup-owner"] != scope.Owner {
			continue
		}
		if h.VersionId == nil || *h.VersionId == "" || *h.VersionId == "null" || h.LastModified == nil {
			return nil, errors.New("backup retention: owned object version is unavailable")
		}
		owned = append(owned, OwnedScheduleObject{o.Key, *h.VersionId, *h.LastModified})
	}
	return owned, nil
}

func DeleteOwnedScheduleObject(ctx context.Context, d Destination, o OwnedScheduleObject, allowPrivate bool) error {
	cl, err := clientFor(ctx, d, allowPrivate)
	if err != nil {
		return err
	}
	_, err = cl.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &d.Bucket, Key: &o.Key, VersionId: &o.Version})
	return storageError(d, err)
}

func ScheduleObjectAbsent(ctx context.Context, d Destination, key string, allowPrivate bool) (bool, error) {
	cl, err := clientFor(ctx, d, allowPrivate)
	if err != nil {
		return false, err
	}
	_, err = cl.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &d.Bucket, Key: &key})
	if status, ok := errors.AsType[interface {
		error
		HTTPStatusCode() int
	}](err); ok && status.HTTPStatusCode() == http.StatusNotFound {
		return true, nil
	}
	return false, storageError(d, err)
}

// Head returns the stored size (ContentLength) of the object at key.
func Head(ctx context.Context, d Destination, key string, allowPrivate bool) (int64, error) {
	cl, err := clientFor(ctx, d, allowPrivate)
	if err != nil {
		return 0, err
	}
	o, err := cl.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &d.Bucket, Key: &key})
	if err != nil {
		return 0, storageError(d, err)
	}
	if o.ContentLength == nil {
		return 0, errors.New("the storage reported no size for the object")
	}
	return *o.ContentLength, nil
}

func List(ctx context.Context, d Destination, prefix string, allowPrivate bool) ([]Object, error) {
	cl, err := clientFor(ctx, d, allowPrivate)
	if err != nil {
		return nil, err
	}
	var out []Object
	p := s3.NewListObjectsV2Paginator(cl, &s3.ListObjectsV2Input{Bucket: &d.Bucket, Prefix: &prefix})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, storageError(d, err)
		}
		for _, o := range page.Contents {
			// A listing entry without a key cannot be matched, kept or
			// deleted; dereferencing it would panic the caller's goroutine.
			if o.Key == nil {
				return nil, errors.New("the storage listed an object without a key")
			}
			obj := Object{Key: *o.Key}
			if o.Size != nil {
				obj.Size = *o.Size
			}
			if o.LastModified != nil {
				obj.LastModified = *o.LastModified
			}
			out = append(out, obj)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastModified.After(out[j].LastModified) })
	return out, nil
}

func Download(ctx context.Context, d Destination, key string, allowPrivate bool) (io.ReadCloser, error) {
	cl, err := clientFor(ctx, d, allowPrivate)
	if err != nil {
		return nil, err
	}
	o, err := cl.GetObject(ctx, &s3.GetObjectInput{Bucket: &d.Bucket, Key: &key})
	if err != nil {
		return nil, storageError(d, err)
	}
	if d.TenantStorage {
		return tenantStorageReader{o.Body}, nil
	}
	return o.Body, nil
}

func Delete(ctx context.Context, d Destination, key string, allowPrivate bool) error {
	cl, err := clientFor(ctx, d, allowPrivate)
	if err != nil {
		return err
	}
	_, err = cl.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &d.Bucket, Key: &key})
	return storageError(d, err)
}
