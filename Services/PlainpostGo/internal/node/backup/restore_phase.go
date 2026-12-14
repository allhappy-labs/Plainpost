package backup

// Restore phase policy lives here so startup recovery, commit replay, and
// record validation cannot grow subtly different phase switches.
func (phase RestorePhase) valid() bool {
	switch phase {
	case RestorePhaseStaging, RestorePhasePrepared, RestorePhaseIntent,
		RestorePhaseDatabaseSwitching, RestorePhaseDatabaseSwitched,
		RestorePhaseAttachmentSwitching, RestorePhaseAttachmentsSwitched,
		RestorePhaseActivating, RestorePhaseActivationRevoked,
		RestorePhaseActivated, RestorePhaseRetiringOld, RestorePhaseRetired,
		RestorePhaseCommitted:
		return true
	default:
		return false
	}
}

func (phase RestorePhase) hasStagedPayload() bool {
	return phase.valid() && phase != RestorePhaseStaging
}

func (phase RestorePhase) needsDeletionCheck() bool {
	return phase.valid() && phase != RestorePhaseStaging && phase != RestorePhasePrepared && phase != RestorePhaseRetired && phase != RestorePhaseCommitted
}

func (phase RestorePhase) usesActiveAuthority() bool {
	return phase == RestorePhaseActivating || phase == RestorePhaseActivationRevoked || phase == RestorePhaseActivated || phase == RestorePhaseRetiringOld
}

func (phase RestorePhase) terminal() bool { return phase == RestorePhaseCommitted }
