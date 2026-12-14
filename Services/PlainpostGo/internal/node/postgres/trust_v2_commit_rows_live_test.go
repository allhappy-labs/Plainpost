package postgres

import (
	"bytes"
	"context"
	"testing"
)

// Migration 0105: a trust commit row and its history entry hold a 512-member
// v2 commit (up to 1 MiB, account.schema.json TrustLimitsV2 commitRowMaxBytes),
// as does the sealed trust head; one byte more is still refused.
func TestLiveTrustV2CommitRowsHoldOneMiB(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	account := liveAccount.String()
	const limit = 1 << 20
	insert := func(revision int, commit, entry []byte) error {
		digest := bytes.Repeat([]byte{byte(revision)}, 32)
		_, err := repository.pool.Exec(ctx, "INSERT INTO node_trust_commits(account_id,epoch,revision,commit_digest,commit_wire,entry_wire) VALUES($1,1,$2,$3,$4,$5)", account, revision, digest, commit, entry)
		return err
	}
	if err := insert(1, bytes.Repeat([]byte{'c'}, limit), bytes.Repeat([]byte{'e'}, limit)); err != nil {
		t.Fatalf("a 1 MiB commit and entry: %v", err)
	}
	if err := insert(2, bytes.Repeat([]byte{'c'}, limit+1), nil); err == nil {
		t.Fatal("a commit of 1 MiB + 1 was accepted")
	}
	if err := insert(3, []byte("c"), bytes.Repeat([]byte{'e'}, limit+1)); err == nil {
		t.Fatal("an entry of 1 MiB + 1 was accepted")
	}
	head := func(ciphertext []byte) error {
		_, err := repository.pool.Exec(ctx, "INSERT INTO node_trust_head(singleton,account_id,node_id,state_revision,algorithm,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key) VALUES(true,$1,'00000000-0000-4000-8000-000000000032',1,'aes-256-gcm+hkdf-sha256-trust-head-envelope-v1',$2,$3,1,$4,$5) ON CONFLICT (tenant_id,singleton) DO UPDATE SET payload_ciphertext=EXCLUDED.payload_ciphertext", account, bytes.Repeat([]byte{0x58}, 12), ciphertext, bytes.Repeat([]byte{0x68}, 12), bytes.Repeat([]byte{0x48}, 48))
		return err
	}
	if err := head(bytes.Repeat([]byte{0x59}, limit+16)); err != nil {
		t.Fatalf("a sealed 1 MiB head: %v", err)
	}
	if err := head(bytes.Repeat([]byte{0x59}, limit+17)); err == nil {
		t.Fatal("a sealed head of 1 MiB + 17 was accepted")
	}
}
