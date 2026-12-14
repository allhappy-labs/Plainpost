package draftsync

// A Node draft save's expected revision (Protocol/draft-sync-v1 node-base-v1; conversation-state design §3.5, #77).
// The Node does the compare-and-set itself (a save names expectedRevision; a mismatch answers conflicted), so the
// only choice here is which revision a save names. A save names its stored base: the Node revision its last applied
// save here left, or the one Keep my version took. Without one, the Node is read: a draft it doesn't have is made on
// this device, so the save creates it (0); a draft it holds was never read here at a known revision, and the save
// never names the Node's current one in its place, which would overwrite an edit made elsewhere since unseen. That is
// a conflict, before anything is sent; Keep my version rebases onto the revision it names. One draft the Node holds
// was saved from here: a first save whose answer was lost, redone after a restart. With no base that save was a
// create from 0, so a Node at RevisionAfterCreate holds exactly what it left (no other writer makes a draft under
// this device's draft ID), and the redo expects that revision; any other revision is a conflict.

// RevisionAfterCreate is the revision a create (a save expecting 0) leaves the draft at: the Node's applied save
// is its expected revision + 2 (+ 1 while it is pending).
const RevisionAfterCreate int64 = 2

// NodeSaveAction is what a Node draft save does.
type NodeSaveAction string

const (
	// NodeSaveSend: sign the save with ExpectedRevision.
	NodeSaveSend NodeSaveAction = "save"
	// NodeSaveConflict: send nothing; the draft's Node revision (Current) is for the person's choice.
	NodeSaveConflict NodeSaveAction = "conflict"
)

// NodeDraft is what the Node holds of a draft: Held false when it answers 404.
type NodeDraft struct {
	Held     bool
	Revision int64
}

// NodeSave is NodeSaveBase's answer.
type NodeSave struct {
	Action NodeSaveAction
	// ExpectedRevision is the revision the save names (0 creates). 0 on a conflict.
	ExpectedRevision int64
	// Current is a conflict's Node revision. 0 when the save goes.
	Current int64
}

// NodeSaveReadsNode is whether a save based on base reads the Node's draft first: only when it has no base.
func NodeSaveReadsNode(base int64) bool { return base <= 0 }

// NodeSaveBase is the expected revision of a Node save of a draft based on base (0: none), given what the Node
// holds of it (read only when NodeSaveReadsNode); redoesLostCreate: the save redoes one whose answer was lost.
func NodeSaveBase(base int64, node NodeDraft, redoesLostCreate bool) NodeSave {
	switch {
	case base > 0:
		return NodeSave{Action: NodeSaveSend, ExpectedRevision: base}
	case node.Held && redoesLostCreate && node.Revision == RevisionAfterCreate:
		return NodeSave{Action: NodeSaveSend, ExpectedRevision: RevisionAfterCreate}
	case node.Held:
		return NodeSave{Action: NodeSaveConflict, Current: max(node.Revision, 0)}
	}
	return NodeSave{Action: NodeSaveSend}
}
