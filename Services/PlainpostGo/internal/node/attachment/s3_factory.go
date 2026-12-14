package attachment

// S3AddressingStyle states how the adapter addresses the configured bucket.
// It deliberately has no AWS SDK representation in its public surface.
type S3AddressingStyle string

const (
	S3AddressingPath    S3AddressingStyle = "path"
	S3AddressingVirtual S3AddressingStyle = "virtual"
)

// S3StaticCredentials is a short-lived handoff from the process credential
// boundary to the S3 adapter. NewS3BlobStore consumes and zeroes these byte
// slices before returning; callers must not retain another copy.
type S3StaticCredentials struct {
	AccessKeyID     []byte
	SecretAccessKey []byte
}

// S3BlobStoreConfig is the Plainpost-owned S3 construction boundary. The AWS
// SDK remains entirely inside the adapter implementation.
type S3BlobStoreConfig struct {
	Endpoint   string
	Region     string
	Bucket     string
	Addressing S3AddressingStyle
	StageRoot  string
	// Namespace selects the store's disjoint key prefix in the bucket and
	// its stage directory below StageRoot: InstallationNamespace in single
	// mode, TenantNamespace in multi mode. The zero value is refused.
	Namespace   Namespace
	Credentials S3StaticCredentials
}

func wipeS3StaticCredentials(credentials *S3StaticCredentials) {
	if credentials == nil {
		return
	}
	for index := range credentials.AccessKeyID {
		credentials.AccessKeyID[index] = 0
	}
	for index := range credentials.SecretAccessKey {
		credentials.SecretAccessKey[index] = 0
	}
	credentials.AccessKeyID = nil
	credentials.SecretAccessKey = nil
}
