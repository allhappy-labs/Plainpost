package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	operationsAdmitDeviceUsage  = "usage: operations admit-device [--person <person ID>]"
	operationsRemoveDeviceUsage = "usage: operations remove-device DEVICE_ID"
	operatorAdmissionOffMessage = "operator admission is turned off on this Node; set PLAINPOST_NODE_OPERATOR_ADMISSION=enabled and restart it to use admit-device and remove-device"
	operatorChainRefusesMessage = "this account was set up so only its own devices can change its device list, and that can't be undone: the setup tool can't add or remove a device here, whatever PLAINPOST_NODE_OPERATOR_ADMISSION says. Remove a device from another of your devices, or use the recovery key if you've lost them all. With neither, start over"
	operatorAdmitPollInterval   = time.Second
)

// openOperationsTrustAuthority opens the Node's trust authority for the
// setup tool: the Node's own keys from its installation state and its trust
// store. Only a Node that is the account (activation v4) has one, and only
// with operator admission turned on. An account can still refuse its commands.
func openOperationsTrustAuthority(ctx context.Context, cfg config.Config) (*accounttrust.LocalAuthority, func() error, error) {
	if !cfg.OperatorAdmission {
		return nil, nil, errors.New(operatorAdmissionOffMessage)
	}
	repository, closeRepository, err := openOperationsRepository(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	// The setup tool writes the sealed trust head, so it opens the secret
	// store as the Node does (the read-only opener has no sealing entropy).
	source, release, err := installationMasterKeys(ctx, cfg, repository)
	if err != nil {
		return nil, nil, joinOperationTeardownErrors(errors.New("node secrets are unavailable"), closeRepository)
	}
	// The store copies the keys when it opens; the provider's copy goes now.
	secretStore, err := repository.NewSecretStore(ctx, source, secrets.StoreOptions{})
	release()
	if err != nil {
		return nil, nil, joinOperationTeardownErrors(errors.New("node secrets are unavailable"), closeRepository)
	}
	closeAll := func() error {
		secretStore.Close()
		return closeRepository()
	}
	installation, err := enrollment.NewPostgresInstallationStateStore(secretStore)
	if err != nil {
		return nil, nil, joinOperationTeardownErrors(errors.New("node activation state is unavailable"), closeAll)
	}
	state, err := installation.Load(ctx)
	if errors.Is(err, enrollment.ErrPreCleanupInstallation) {
		return nil, nil, joinOperationTeardownErrors(enrollment.ErrPreCleanupInstallation, closeAll)
	}
	if err != nil {
		return nil, nil, joinOperationTeardownErrors(errors.New("node activation state is unavailable"), closeAll)
	}
	if state.Active == nil {
		return nil, nil, joinOperationTeardownErrors(errors.New("this Node is not set up yet; set it up from a device with its Server Setup file"), closeAll)
	}
	store, err := accounttrust.NewPostgresStore(secretStore, state.Active.AccountID, state.Active.NodeID)
	if err != nil {
		return nil, nil, joinOperationTeardownErrors(errors.New("node trust store is unavailable"), closeAll)
	}
	// The tool's removals and admissions take a departed person's private
	// data, or clear a returning person's departure, as the Node's own do.
	store.SetPersonEffects(personEffects(repository, state.Active.AccountID))
	authority, err := accounttrust.NewLocalAuthority(accounttrust.LocalAuthorityConfig{Store: store, Account: state.Active.AccountID, Keys: nodeKeys(state.Identity), Endpoints: nodeEndpoints(cfg), OperatorAdmission: cfg.OperatorAdmission})
	if err != nil {
		return nil, nil, joinOperationTeardownErrors(errors.New("node trust authority is unavailable"), closeAll)
	}
	return authority, closeAll, nil
}

func runLocalAdmitDevice(ctx context.Context, person *account.PersonID, stdout io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	return runLocalAdmitDeviceWithConfig(ctx, cfg, person, stdout, operatorAdmitPollInterval)
}

// parseOperationsPerson reads admit-device's arguments: none, or --person and
// a person ID from a device's Sync Node page.
func parseOperationsPerson(args []string) (*account.PersonID, error) {
	switch {
	case len(args) == 0:
		return nil, nil
	case len(args) == 2 && args[0] == "--person":
		parsed, err := identity.ParseDeviceID(args[1])
		if err != nil || parsed.IsZero() || parsed.String() != args[1] {
			return nil, errors.New("person ID is not valid; copy it from a device's Sync Node page")
		}
		person := account.PersonID(parsed)
		return &person, nil
	default:
		return nil, errors.New(operationsAdmitDeviceUsage)
	}
}

// runLocalAdmitDeviceWithConfig mints a join code, prints it, and waits for
// the new device's request; the Node then admits the device with a state it
// signs: for person with that person's role, or (person nil) a new person as
// member, or on a personal account its one person. Admitting a device for an
// admin person gives it admin authority, which the tool says; the account's
// admins are shown every operator admission.
func runLocalAdmitDeviceWithConfig(ctx context.Context, cfg config.Config, person *account.PersonID, stdout io.Writer, poll time.Duration) (err error) {
	authority, closeAll, err := openOperationsTrustAuthority(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { err = joinOperationTeardownErrors(err, closeAll) }()
	offer, err := authority.NewOperatorOffer(ctx, nil)
	if err != nil {
		return operatorError(err)
	}
	if _, err := fmt.Fprintf(stdout, "Open this code on the device to add, or paste it into \"Join with a Code\". It works once, until %s:\n\n%s\n\nTo show it as a QR code: qrencode -t ansiutf8 '<code>'\nWaiting for the device...\n", offer.Offer.ExpiresAt.UTC().Format(time.RFC3339), offer.URL); err != nil {
		return err
	}
	for {
		pending, found, err := authority.OperatorPending(ctx, offer.Offer.OfferID)
		if err != nil {
			return operatorError(err)
		}
		if found {
			head, admitted, err := authority.OperatorAdmit(ctx, offer.Offer.OfferID, person)
			if err != nil {
				return operatorError(err)
			}
			if _, err = fmt.Fprintf(stdout, "Added %q (%s), device %s, person %s as %s. Trust revision %d.\n", pending.Request.Label, pending.Request.Platform, pending.Request.DeviceID, identity.DeviceID(admitted.PersonID), admitted.Role, head.Checkpoint.Revision); err != nil {
				return err
			}
			if admitted.Role == account.RoleAdmin {
				_, err = fmt.Fprintln(stdout, "This device has admin authority: it can add and remove anyone's devices. The account's admins see this admission and can undo it.")
			}
			return err
		}
		if !time.Now().Before(offer.Offer.ExpiresAt) {
			return errors.New("the code expired before a device used it; run admit-device again")
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func runLocalRemoveDevice(ctx context.Context, device identity.DeviceID, stdout io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	return runLocalRemoveDeviceWithConfig(ctx, cfg, device, stdout)
}

// runLocalRemoveDeviceWithConfig removes a device with a state the Node
// signs. An account whose policy refuses the setup tool refuses this too.
func runLocalRemoveDeviceWithConfig(ctx context.Context, cfg config.Config, device identity.DeviceID, stdout io.Writer) (err error) {
	authority, closeAll, err := openOperationsTrustAuthority(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { err = joinOperationTeardownErrors(err, closeAll) }()
	head, err := authority.OperatorRemove(ctx, device)
	if err != nil {
		return operatorError(err)
	}
	_, err = fmt.Fprintf(stdout, "Removed device %s. Trust revision %d.\n", device, head.Checkpoint.Revision)
	return err
}

func parseOperationsDeviceID(args []string) (identity.DeviceID, error) {
	if len(args) != 1 {
		return identity.DeviceID{}, errors.New(operationsRemoveDeviceUsage)
	}
	device, err := identity.ParseDeviceID(args[0])
	if err != nil || device.String() != args[0] {
		return identity.DeviceID{}, errors.New("device ID is not valid; copy it from a device's Sync Node page")
	}
	return device, nil
}

func operatorError(err error) error {
	switch {
	case errors.Is(err, accounttrust.ErrChainRefusesOperator):
		return errors.New(operatorChainRefusesMessage)
	case errors.Is(err, accounttrust.ErrOperatorAdmissionOff):
		return errors.New(operatorAdmissionOffMessage)
	case errors.Is(err, accounttrust.ErrNodeTarget):
		return errors.New("the Sync Node can't remove itself")
	case errors.Is(err, accounttrust.ErrPersonNotFound):
		return errors.New("no such person in this account (a personal account has one person; leave out --person)")
	case errors.Is(err, accounttrust.ErrNotFound):
		return errors.New("no such device in this account")
	case errors.Is(err, accounttrust.ErrRefused):
		return errors.New("the change was refused; the code may be used or expired")
	case errors.Is(err, accounttrust.ErrStaleParent):
		return errors.New("the account changed meanwhile; run the command again")
	default:
		return errors.New("the Node's trust state is unavailable")
	}
}
