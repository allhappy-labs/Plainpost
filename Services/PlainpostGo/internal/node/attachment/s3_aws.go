//go:build darwin || linux

package attachment

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// NewS3BlobStore creates the SDK client behind the Plainpost-owned adapter
// boundary. It consumes and zeros config.Credentials on every path.
func NewS3BlobStore(config S3BlobStoreConfig) (BlobStore, error) {
	defer wipeS3StaticCredentials(&config.Credentials)
	if !validS3FactoryConfig(config) {
		return nil, ErrInvalid
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok || transport == nil {
		return nil, ErrUnavailable
	}
	clonedTransport := transport.Clone()
	// A signed request must never be redirected through process-wide proxy
	// configuration to an unconfigured endpoint.
	clonedTransport.Proxy = nil
	client := awss3.NewFromConfig(aws.Config{
		Region:      config.Region,
		Credentials: credentials.NewStaticCredentialsProvider(string(config.Credentials.AccessKeyID), string(config.Credentials.SecretAccessKey), ""),
		HTTPClient: &http.Client{Transport: clonedTransport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		Retryer: func() aws.Retryer { return aws.NopRetryer{} },
	}, func(options *awss3.Options) {
		options.BaseEndpoint = aws.String(config.Endpoint)
		options.UsePathStyle = config.Addressing == S3AddressingPath
		options.Retryer = aws.NopRetryer{}
		options.RetryMaxAttempts = 1
	})
	return newS3BlobStore(s3BlobStoreConfig{
		client:    &awsS3Client{client: client},
		bucket:    config.Bucket,
		prefix:    config.Namespace.prefix(),
		stageRoot: config.StageRoot,
	})
}

func validS3FactoryConfig(config S3BlobStoreConfig) bool {
	if !config.Namespace.valid || !validS3Bucket(config.Bucket) || !validS3FactoryRegion(config.Region) || config.StageRoot == "" ||
		(config.Addressing != S3AddressingPath && config.Addressing != S3AddressingVirtual) ||
		!validS3FactoryEndpoint(config.Endpoint) {
		return false
	}
	return validS3FactoryCredential(config.Credentials.AccessKeyID) && validS3FactoryCredential(config.Credentials.SecretAccessKey)
}

func validS3FactoryEndpoint(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil || parsed == nil || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return false
	}
	if parsed.Scheme == "https" {
		return true
	}
	if parsed.Scheme != "http" {
		return false
	}
	if strings.EqualFold(parsed.Hostname(), "localhost") {
		return true
	}
	address, err := netip.ParseAddr(parsed.Hostname())
	return err == nil && address.IsLoopback()
}

func validS3FactoryRegion(value string) bool {
	if len(value) < 3 || len(value) > 64 || value[0] == '-' || value[len(value)-1] == '-' {
		return false
	}
	for _, character := range value {
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') && character != '-' {
			return false
		}
	}
	return true
}

func validS3FactoryCredential(value []byte) bool {
	if len(value) == 0 || len(value) > 1024 {
		return false
	}
	for _, character := range value {
		if character < 0x21 || character > 0x7e {
			return false
		}
	}
	return true
}

// awsS3Client is the only AWS SDK boundary. It translates every SDK result and
// failure to private, opaque adapter values before attachment policy sees it.
// In particular, it does not retain an ETag, endpoint, request ID, credential,
// bucket/key, or raw SDK error in a returned value.
type awsS3Client struct{ client *awss3.Client }

func (c *awsS3Client) BucketVersioning(ctx context.Context, bucket string) (s3BucketVersioning, error) {
	out, err := c.client.GetBucketVersioning(ctx, &awss3.GetBucketVersioningInput{Bucket: aws.String(bucket)})
	if err != nil {
		return s3VersioningUnknown, s3AWSFailure(err)
	}
	switch out.Status {
	case types.BucketVersioningStatusEnabled:
		return s3VersioningEnabled, nil
	case types.BucketVersioningStatusSuspended:
		return s3VersioningSuspended, nil
	default:
		return s3VersioningUnknown, nil
	}
}

func (c *awsS3Client) PutObject(ctx context.Context, request s3PutRequest) (s3PutResult, error) {
	input := &awss3.PutObjectInput{
		Bucket:         aws.String(request.bucket),
		Key:            aws.String(request.key),
		Body:           request.body,
		ContentLength:  aws.Int64(s3AWSLength(request.size)),
		ChecksumSHA256: aws.String(request.checksum),
	}
	if request.ifNoneMatch {
		input.IfNoneMatch = aws.String("*")
	}
	out, err := c.client.PutObject(ctx, input)
	if err != nil {
		return s3PutResult{}, s3AWSFailure(err)
	}
	return s3PutResult{version: aws.ToString(out.VersionId)}, nil
}

func (c *awsS3Client) CreateMultipart(ctx context.Context, request s3CreateMultipartRequest) (s3CreateMultipartResult, error) {
	out, err := c.client.CreateMultipartUpload(ctx, &awss3.CreateMultipartUploadInput{
		Bucket:            aws.String(request.bucket),
		Key:               aws.String(request.key),
		ChecksumAlgorithm: types.ChecksumAlgorithmSha256,
		ChecksumType:      types.ChecksumTypeComposite,
	})
	if err != nil {
		return s3CreateMultipartResult{}, s3AWSFailure(err)
	}
	return s3CreateMultipartResult{uploadID: aws.ToString(out.UploadId)}, nil
}

func (c *awsS3Client) UploadPart(ctx context.Context, request s3UploadPartRequest) (s3UploadPartResult, error) {
	out, err := c.client.UploadPart(ctx, &awss3.UploadPartInput{
		Bucket:         aws.String(request.bucket),
		Key:            aws.String(request.key),
		UploadId:       aws.String(request.uploadID),
		PartNumber:     aws.Int32(request.number),
		Body:           request.body,
		ContentLength:  aws.Int64(s3AWSLength(request.size)),
		ChecksumSHA256: aws.String(request.checksum),
	})
	if err != nil {
		return s3UploadPartResult{}, s3AWSFailure(err)
	}
	return s3UploadPartResult{etag: aws.ToString(out.ETag), checksum: aws.ToString(out.ChecksumSHA256)}, nil
}

func (c *awsS3Client) CompleteMultipart(ctx context.Context, request s3CompleteMultipartRequest) (s3CompleteMultipartResult, error) {
	parts := make([]types.CompletedPart, 0, len(request.parts))
	for _, part := range request.parts {
		parts = append(parts, types.CompletedPart{
			PartNumber:     aws.Int32(part.number),
			ETag:           aws.String(part.etag),
			ChecksumSHA256: aws.String(part.checksum),
		})
	}
	input := &awss3.CompleteMultipartUploadInput{
		Bucket:          aws.String(request.bucket),
		Key:             aws.String(request.key),
		UploadId:        aws.String(request.uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
		ChecksumType:    types.ChecksumTypeComposite,
		MpuObjectSize:   aws.Int64(s3AWSLength(request.size)),
	}
	if request.ifNoneMatch {
		input.IfNoneMatch = aws.String("*")
	}
	out, err := c.client.CompleteMultipartUpload(ctx, input)
	if err != nil {
		return s3CompleteMultipartResult{}, s3AWSFailure(err)
	}
	return s3CompleteMultipartResult{version: aws.ToString(out.VersionId), checksum: aws.ToString(out.ChecksumSHA256)}, nil
}

func (c *awsS3Client) AbortMultipart(ctx context.Context, request s3AbortMultipartRequest) error {
	_, err := c.client.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{
		Bucket: aws.String(request.bucket), Key: aws.String(request.key), UploadId: aws.String(request.uploadID),
	})
	return s3AWSFailure(err)
}

func (c *awsS3Client) HeadObject(ctx context.Context, request s3HeadRequest) (s3HeadResult, error) {
	out, err := c.client.HeadObject(ctx, &awss3.HeadObjectInput{
		Bucket: aws.String(request.bucket), Key: aws.String(request.key), VersionId: aws.String(request.version),
		ChecksumMode: types.ChecksumModeEnabled,
	})
	if err != nil {
		return s3HeadResult{}, s3AWSFailure(err)
	}
	size, ok := s3AWSUint64(out.ContentLength)
	if !ok || out.LastModified == nil {
		return s3HeadResult{}, s3Failure{kind: s3FailureCorrupt}
	}
	return s3HeadResult{
		version: aws.ToString(out.VersionId), size: size, created: aws.ToTime(out.LastModified).UTC(),
		checksum: aws.ToString(out.ChecksumSHA256),
	}, nil
}

func (c *awsS3Client) GetObject(ctx context.Context, request s3GetRequest) (s3GetResult, error) {
	out, err := c.client.GetObject(ctx, &awss3.GetObjectInput{
		Bucket: aws.String(request.bucket), Key: aws.String(request.key), VersionId: aws.String(request.version),
	})
	if err != nil {
		return s3GetResult{}, s3AWSFailure(err)
	}
	size, ok := s3AWSUint64(out.ContentLength)
	if !ok || out.Body == nil {
		if out.Body != nil {
			_ = out.Body.Close()
		}
		return s3GetResult{}, s3Failure{kind: s3FailureCorrupt}
	}
	return s3GetResult{body: out.Body, version: aws.ToString(out.VersionId), size: size}, nil
}

func (c *awsS3Client) DeleteObject(ctx context.Context, request s3DeleteRequest) error {
	_, err := c.client.DeleteObject(ctx, &awss3.DeleteObjectInput{
		Bucket: aws.String(request.bucket), Key: aws.String(request.key), VersionId: aws.String(request.version),
	})
	return s3AWSFailure(err)
}

// DeleteObjects is the multi-object delete (s3BatchDeleter). Quiet mode lists only
// the objects that failed; one already gone counts as deleted.
func (c *awsS3Client) DeleteObjects(ctx context.Context, request s3DeleteObjectsRequest) ([]s3DeleteRequest, error) {
	if len(request.objects) == 0 {
		return nil, nil
	}
	if len(request.objects) > s3MaxBatchDelete {
		return nil, s3Failure{kind: s3FailureCorrupt}
	}
	identifiers := make([]types.ObjectIdentifier, 0, len(request.objects))
	for _, object := range request.objects {
		identifiers = append(identifiers, types.ObjectIdentifier{Key: aws.String(object.key), VersionId: aws.String(object.version)})
	}
	out, err := c.client.DeleteObjects(ctx, &awss3.DeleteObjectsInput{
		Bucket: aws.String(request.bucket), Delete: &types.Delete{Objects: identifiers, Quiet: aws.Bool(true)},
	})
	if err != nil {
		return nil, s3AWSFailure(err)
	}
	var failed []s3DeleteRequest
	for _, value := range out.Errors {
		if s3AWSCodeIn(aws.ToString(value.Code), "NoSuchKey", "NoSuchVersion", "NotFound") {
			continue
		}
		failed = append(failed, s3DeleteRequest{bucket: request.bucket, key: aws.ToString(value.Key), version: aws.ToString(value.VersionId)})
	}
	return failed, nil
}

func (c *awsS3Client) ListObjectVersions(ctx context.Context, request s3ListVersionsRequest) (s3ListVersionsResult, error) {
	maximum := int32(1000)
	if request.limit > 0 && request.limit < maximum {
		maximum = request.limit
	}
	input := &awss3.ListObjectVersionsInput{
		Bucket: aws.String(request.bucket), Prefix: aws.String(request.prefix), MaxKeys: aws.Int32(maximum),
	}
	if request.keyMarker != "" {
		input.KeyMarker = aws.String(request.keyMarker)
	}
	if request.versionMark != "" {
		input.VersionIdMarker = aws.String(request.versionMark)
	}
	out, err := c.client.ListObjectVersions(ctx, input)
	if err != nil {
		return s3ListVersionsResult{}, s3AWSFailure(err)
	}
	result := s3ListVersionsResult{
		nextKeyMarker: aws.ToString(out.NextKeyMarker), nextVersionMarker: aws.ToString(out.NextVersionIdMarker), more: aws.ToBool(out.IsTruncated),
	}
	result.values = make([]s3ObjectVersion, 0, len(out.Versions)+len(out.DeleteMarkers))
	for _, value := range out.Versions {
		size, ok := s3AWSUint64(value.Size)
		if !ok || value.LastModified == nil {
			return s3ListVersionsResult{}, s3Failure{kind: s3FailureCorrupt}
		}
		result.values = append(result.values, s3ObjectVersion{
			key: aws.ToString(value.Key), version: aws.ToString(value.VersionId), size: size, created: aws.ToTime(value.LastModified).UTC(),
		})
	}
	for _, value := range out.DeleteMarkers {
		if value.LastModified == nil {
			return s3ListVersionsResult{}, s3Failure{kind: s3FailureCorrupt}
		}
		result.values = append(result.values, s3ObjectVersion{
			key: aws.ToString(value.Key), version: aws.ToString(value.VersionId), created: aws.ToTime(value.LastModified).UTC(), deleteMarker: true,
		})
	}
	return result, nil
}

func (c *awsS3Client) ListMultipartUploads(ctx context.Context, request s3ListMultipartRequest) (s3ListMultipartResult, error) {
	maximum := int32(1000)
	if request.limit > 0 && request.limit < maximum {
		maximum = request.limit
	}
	input := &awss3.ListMultipartUploadsInput{
		Bucket: aws.String(request.bucket), Prefix: aws.String(request.prefix), MaxUploads: aws.Int32(maximum),
	}
	if request.keyMarker != "" {
		input.KeyMarker = aws.String(request.keyMarker)
	}
	if request.uploadIDMark != "" {
		input.UploadIdMarker = aws.String(request.uploadIDMark)
	}
	out, err := c.client.ListMultipartUploads(ctx, input)
	if err != nil {
		return s3ListMultipartResult{}, s3AWSFailure(err)
	}
	result := s3ListMultipartResult{
		nextKeyMarker: aws.ToString(out.NextKeyMarker), nextUploadMarker: aws.ToString(out.NextUploadIdMarker), more: aws.ToBool(out.IsTruncated),
		values: make([]s3MultipartUpload, 0, len(out.Uploads)),
	}
	for _, value := range out.Uploads {
		if value.Initiated == nil {
			return s3ListMultipartResult{}, s3Failure{kind: s3FailureCorrupt}
		}
		result.values = append(result.values, s3MultipartUpload{
			key: aws.ToString(value.Key), uploadID: aws.ToString(value.UploadId), created: aws.ToTime(value.Initiated).UTC(),
		})
	}
	return result, nil
}

func s3AWSLength(value uint64) int64 {
	// Every stage cap is far below MaxInt64. The guard keeps this adapter safe
	// if its private request type is ever constructed incorrectly.
	if value > uint64(^uint64(0)>>1) {
		return -1
	}
	return int64(value)
}

func s3AWSUint64(value *int64) (uint64, bool) {
	if value == nil || *value < 0 {
		return 0, false
	}
	return uint64(*value), true
}

func s3AWSFailure(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}

	status := 0
	retryAfter := time.Duration(0)
	var response *awshttp.ResponseError
	if errors.As(err, &response) && response != nil && response.Response != nil && response.Response.Response != nil {
		status = response.HTTPStatusCode()
		retryAfter = s3AWSRetryAfter(response.Response.Header.Get("Retry-After"))
	}
	var api smithy.APIError
	code := ""
	if errors.As(err, &api) && api != nil {
		code = api.ErrorCode()
	}

	switch {
	case status == http.StatusNotFound || s3AWSCodeIn(code, "NoSuchKey", "NoSuchVersion", "NoSuchUpload", "NotFound"):
		return s3Failure{kind: s3FailureNotFound}
	case status == http.StatusPreconditionFailed:
		return s3Failure{kind: s3FailurePrecondition}
	case status == http.StatusConflict && code == "ConditionalRequestConflict":
		return s3Failure{kind: s3FailureConditionalConflict}
	case status == http.StatusTooManyRequests || status >= http.StatusInternalServerError:
		return s3Failure{kind: s3FailureRetryable, retryAfter: retryAfter}
	case status == http.StatusUnauthorized || status == http.StatusForbidden || s3AWSCodeIn(code, "AccessDenied", "InvalidAccessKeyId", "SignatureDoesNotMatch", "RequestTimeTooSkewed", "ExpiredToken", "InvalidToken"):
		return s3Failure{kind: s3FailurePermission}
	case s3AWSCodeIn(code, "BadDigest", "InvalidDigest", "InvalidRequest", "InvalidPart", "InvalidPartOrder", "InvalidChecksum"):
		return s3Failure{kind: s3FailureCorrupt}
	case s3AWSRetryableTransport(err):
		return s3Failure{kind: s3FailureRetryable}
	default:
		return s3Failure{kind: s3FailureUnknown}
	}
}

func s3AWSCodeIn(value string, candidates ...string) bool {
	for _, candidate := range candidates {
		if value == candidate {
			return true
		}
	}
	return false
}

func s3AWSRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds > 0 && seconds <= int64(attachmentDeadline/time.Second) {
		return time.Duration(seconds) * time.Second
	}
	if deadline, err := http.ParseTime(value); err == nil {
		if delay := time.Until(deadline); delay > 0 && delay <= attachmentDeadline {
			return delay
		}
	}
	return 0
}

func s3AWSRetryableTransport(err error) bool {
	var certificate x509.UnknownAuthorityError
	if errors.As(err, &certificate) {
		return false
	}
	var certificateInvalid x509.CertificateInvalidError
	if errors.As(err, &certificateInvalid) {
		return false
	}
	var hostMismatch x509.HostnameError
	if errors.As(err, &hostMismatch) {
		return false
	}
	var record tls.RecordHeaderError
	if errors.As(err, &record) {
		return false
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr != nil {
		if urlErr.Timeout() {
			return true
		}
	}
	var network net.Error
	return errors.As(err, &network) && network != nil
}

var _ s3Client = (*awsS3Client)(nil)
