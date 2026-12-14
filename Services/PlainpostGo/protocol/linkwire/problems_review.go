package linkwire

// Problem codes added by the Batch 7 review.
const (
	// ProblemNodeKeyMismatch: Central already binds the Node ID to other
	// keys (an active link, or the Sync Node device record of a Central
	// account). A Node ID never moves to another key.
	ProblemNodeKeyMismatch = "node-key-mismatch"
	// ProblemTooManyLinks: the Apple identity already holds the most active
	// links Central keeps for one identity.
	ProblemTooManyLinks = "too-many-links"
)
