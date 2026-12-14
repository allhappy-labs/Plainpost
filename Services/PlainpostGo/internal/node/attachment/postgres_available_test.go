package attachment

import (
	"errors"
	"testing"
)

// TestPostgresAvailableRetainsExactPublishingStage catches the finalization
// boundary between the durable publish intent and available state. A valid
// intent necessarily has a nonzero stage ID; it remains on the binding until
// the single available transaction clears both binding and blob stage facts.
func TestPostgresAvailableRetainsExactPublishingStage(t *testing.T) {
	value := testPublishedFilesystemPublication(t)
	persistedStage := append([]byte(nil), value.stage.bytes[:]...)
	persistedNonce := append([]byte(nil), value.reference.nonce[:]...)
	persistedWrapped := append([]byte(nil), value.reference.ciphertext[:]...)

	if err := validateAvailablePublishingIntent(1, persistedStage, persistedNonce, persistedWrapped, value); err != nil {
		t.Fatal("available rejected an exact nonzero publishing intent")
	}

	zeroStage := value
	zeroStage.stage = StageID{}
	if err := validateAvailablePublishingIntent(1, persistedStage, persistedNonce, persistedWrapped, zeroStage); !errors.Is(err, ErrCorrupt) {
		t.Fatal("available accepted a zero publishing stage")
	}

	staleStage := append([]byte(nil), persistedStage...)
	staleStage[0]++
	if err := validateAvailablePublishingIntent(1, staleStage, persistedNonce, persistedWrapped, value); !errors.Is(err, ErrConflict) {
		t.Fatal("available accepted a changed publishing stage receipt")
	}

	staleWrapper := append([]byte(nil), persistedWrapped...)
	staleWrapper[0]++
	if err := validateAvailablePublishingIntent(1, persistedStage, persistedNonce, staleWrapper, value); !errors.Is(err, ErrConflict) {
		t.Fatal("available accepted a changed publishing wrapper receipt")
	}
}

func testPublishedFilesystemPublication(t *testing.T) publication {
	return testPublishedFilesystemPublicationSize(t, 0, 121)
}

func testPublishedFilesystemPublicationSize(t *testing.T, plaintextSize uint64, seed byte) publication {
	t.Helper()
	key := testBlobKey(seed)
	stage := StageID{}
	for index := range stage.bytes {
		stage.bytes[index] = byte(index + 1)
	}
	object, err := newStoredObject(key, "", ciphertextSizeForPlaintext(plaintextSize))
	if err != nil {
		t.Fatal("construct published filesystem object")
	}
	value := publication{
		stage:   stage,
		blob:    key,
		backend: attachmentBackendFilesystem,
		object:  object,
		envelope: blobEnvelope{
			plaintextSize:  plaintextSize,
			ciphertextSize: object.ciphertextSize,
		},
	}
	for index := range value.publishToken {
		value.publishToken[index] = byte(index + 1)
	}
	for index := range value.reference.nonce {
		value.reference.nonce[index] = byte(index + 1)
	}
	for index := range value.reference.ciphertext {
		value.reference.ciphertext[index] = byte(index + 1)
	}
	if !validPublishedObject(value) {
		t.Fatal("fixture is not a valid exact publishing intent")
	}
	return value
}
