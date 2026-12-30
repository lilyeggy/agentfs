package remote

import (
	"encoding/json"
	"errors"

	"agentfs/pkg/storage"
)

// Wire operation types accepted by POST /v1/storage/tx.
const (
	opCheckLease   = "check_lease"
	opPut          = "put"
	opPutIfAbsent  = "put_if_absent"
	opCASBranch    = "cas_branch"
	opDeleteBranch = "delete_branch_cas"
	opPutLease     = "put_lease"
)

type wireObject struct {
	Hash string `json:"hash"`
	Kind string `json:"kind"`
	Data []byte `json:"data"`
}

func toWireObject(obj storage.Object) wireObject {
	return wireObject{Hash: obj.Hash, Kind: obj.Kind, Data: obj.Data}
}

func (o wireObject) toStorage() storage.Object {
	return storage.Object{Hash: o.Hash, Kind: o.Kind, Data: o.Data}
}

type wireLease struct {
	NS        string `json:"ns"`
	Branch    string `json:"branch"`
	Owner     string `json:"owner"`
	Epoch     int64  `json:"epoch"`
	ExpiresAt int64  `json:"expires_at"`
}

func toWireLease(rec storage.LeaseRecord) wireLease {
	return wireLease{
		NS:        rec.NS,
		Branch:    rec.Branch,
		Owner:     rec.Owner,
		Epoch:     rec.Epoch,
		ExpiresAt: rec.ExpiresAt,
	}
}

func (l wireLease) toStorage() storage.LeaseRecord {
	return storage.LeaseRecord{
		NS:        l.NS,
		Branch:    l.Branch,
		Owner:     l.Owner,
		Epoch:     l.Epoch,
		ExpiresAt: l.ExpiresAt,
	}
}

type wireBranch struct {
	Name string `json:"name"`
	Head string `json:"head"`
}

type wireMeta struct {
	NS   string `json:"ns"`
	Data []byte `json:"data"`
}

type txRequest struct {
	NS  string `json:"ns"`
	Ops []txOp `json:"ops"`
}

// txOp is one staged operation in a client batch. Fields not relevant to a
// given Type are omitted from JSON.
type txOp struct {
	Type string `json:"type"`

	Branch    string `json:"branch,omitempty"`
	Owner     string `json:"owner,omitempty"`
	Epoch     int64  `json:"epoch,omitempty"`
	NowMs     int64  `json:"now_ms,omitempty"`
	ExpiresAt int64  `json:"expires_at,omitempty"`

	Object *wireObject `json:"object,omitempty"`

	Name         string `json:"name,omitempty"`
	OldHead      string `json:"old_head,omitempty"`
	NewHead      string `json:"new_head,omitempty"`
	ExpectedHead string `json:"expected_head,omitempty"`
}

type errorEnvelope struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Error   string `json:"error"`
}

func decodeErrorEnvelope(data []byte) (code, message string) {
	var env errorEnvelope
	if err := json.Unmarshal(data, &env); err == nil {
		code = env.Code
		message = env.Message
		if message == "" {
			message = env.Error
		}
	}
	return code, message
}

type acquireLeaseResponse struct {
	Granted      bool      `json:"granted"`
	EpochChanged bool      `json:"epoch_changed"`
	Lease        wireLease `json:"lease"`
}

type releaseLeaseResponse struct {
	Released bool `json:"released"`
}

type leaseResponse struct {
	Lease wireLease `json:"lease"`
}

type branchResponse struct {
	Head string `json:"head"`
}

type branchesResponse struct {
	Branches []wireBranch `json:"branches"`
}

type metasResponse struct {
	Metas []wireMeta `json:"metas"`
}

type nsRequest struct {
	NS string `json:"ns"`
}

type acquireLeaseRequest struct {
	NS     string `json:"ns"`
	Branch string `json:"branch"`
	Owner  string `json:"owner"`
	TTLMs  int64  `json:"ttl_ms"`
	NowMs  int64  `json:"now_ms"`
}

type releaseLeaseRequest struct {
	NS     string `json:"ns"`
	Branch string `json:"branch"`
	Owner  string `json:"owner"`
	Epoch  int64  `json:"epoch"`
}

// Internal server-side sentinels. They never cross the wire directly; the
// server maps them to HTTP status/code responses.
var (
	errBadRequest = errors.New("remote: bad request")
	errBatchCAS   = errors.New("remote: batch branch CAS failed")
)
