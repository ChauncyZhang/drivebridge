package manager

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/rclone/rclone/internal/bridge/platform"
)

// Recovery is optional metadata for the existing mirror-first protocol. Plans
// and raw content-addressed objects become durable BEFORE target journal I/O.
// They authorize restoring absent pieces, never discarding a later writer.
type historyRootRecoveryPlan struct {
	Schema       int      `json:"schema"`
	Journal      string   `json:"journal"`
	IdentityHash string   `json:"identity_hash"`
	Instance     string   `json:"instance"`
	Genesis      string   `json:"genesis"`
	Tip          string   `json:"tip"`
	Records      []string `json:"records"`
}

func rootRecoveryObject(name, hash string) string {
	return filepath.Join(name+".recovery", "objects", hash+".json")
}
func rootRecoveryPlans(name string) string { return filepath.Join(name+".recovery", "plans") }

func rootRecoveryHashFile(name string) (string, bool) {
	hash := strings.TrimSuffix(name, ".json")
	decoded, err := hex.DecodeString(hash)
	return hash, err == nil && len(decoded) == 32 && hash == strings.ToLower(hash) && name == hash+".json"
}

func readRootRecoveryRecords(ctx context.Context, name, identity string) (map[string][]byte, error) {
	out := map[string][]byte{}
	dir := name + ".checkpoints"
	if err := platform.CheckNoSymlinks(dir); err != nil {
		return nil, err
	}
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if len(files) > 100000 {
		return nil, ErrHistoryProtectionSnapshot
	}
	total := 0
	for _, file := range files {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		if strings.HasPrefix(file.Name(), ".state-") && file.Type().IsRegular() {
			continue
		}
		hash, ok := rootRecoveryHashFile(file.Name())
		if !ok {
			return nil, ErrHistoryProtectionSnapshot
		}
		var record historyRootCheckpoint
		raw, e := readHistoryRootJSON(filepath.Join(dir, file.Name()), &record)
		if e != nil {
			return nil, e
		}
		total += len(raw)
		if total > 128<<20 {
			return nil, ErrHistoryProtectionSnapshot
		}
		if _, e = decodeHistoryRootCheckpoint(raw, hash, identity); e != nil {
			return nil, e
		}
		out[hash] = raw
	}
	return out, nil
}

func rootRecoveryChain(raw map[string][]byte, identity string) (historyRootJournal, []string, error) {
	j := historyRootJournal{Records: map[string]historyRootCheckpoint{}}
	children := map[string]string{}
	total := 0
	if len(raw) == 0 || len(raw) > 100000 {
		return j, nil, ErrHistoryProtectionSnapshot
	}
	for hash, data := range raw {
		total += len(data)
		if total > 128<<20 {
			return j, nil, ErrHistoryProtectionSnapshot
		}
		record, err := decodeHistoryRootCheckpoint(data, hash, identity)
		if err != nil {
			return j, nil, err
		}
		if _, ok := children[record.Previous]; ok {
			return j, nil, ErrHistoryProtectionSnapshot
		}
		children[record.Previous] = hash
		j.Records[hash] = record
	}
	var order []string
	for hash := children[""]; hash != ""; hash = children[hash] {
		if len(order) >= len(raw) {
			return j, nil, ErrHistoryProtectionSnapshot
		}
		if j.Tip != "" && !validHistoryRootSuccessor(j.Records[j.Tip].Catalogue, j.Records[hash].Catalogue) {
			return j, nil, ErrHistoryProtectionSnapshot
		}
		order = append(order, hash)
		j.Tip = hash
	}
	if len(order) != len(raw) {
		return j, nil, ErrHistoryProtectionSnapshot
	}
	j.Head = j.Tip
	return j, order, nil
}

func persistRootRecoveryPlan(ctx context.Context, name, identity string, raw map[string][]byte) error {
	j, order, err := rootRecoveryChain(raw, identity)
	if err != nil {
		return err
	}
	for _, hash := range order {
		if err = ctx.Err(); err != nil {
			return err
		}
		if _, err = immutableHistoryRootBytes(rootRecoveryObject(name, hash), raw[hash]); err != nil {
			return err
		}
	}
	c := j.Records[j.Tip].Catalogue
	plan := historyRootRecoveryPlan{Schema: 1, Journal: name, IdentityHash: identity, Instance: c.Instance, Genesis: order[0], Tip: j.Tip, Records: order}
	data, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	hash := historyRootDigest(append(data, '\n'))
	if err = ctx.Err(); err != nil {
		return err
	}
	_, err = immutableHistoryRootJSON(filepath.Join(rootRecoveryPlans(name), hash+".json"), plan)
	return err
}

func prepareRootCheckpointRecovery(ctx context.Context, name string, record historyRootCheckpoint) error {
	identity := record.Catalogue.IdentityHash
	raw, err := readRootRecoveryRecords(ctx, name, identity)
	if err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	raw[historyRootDigest(data)] = data
	return persistRootRecoveryPlan(ctx, name, identity, raw)
}

type historyRootRecoveryObjectBackup struct {
	Schema   int    `json:"schema"`
	Journal  string `json:"journal"`
	Expected string `json:"expected"`
	Raw      []byte `json:"raw"`
}

func loadRootRecoveryObject(ctx context.Context, name, key, identity string, fallback map[string][]byte) ([]byte, error) {
	path := rootRecoveryObject(name, key)
	if err := platform.CheckNoSymlinks(path); err != nil {
		return nil, err
	}
	info, statErr := os.Stat(path)
	var damaged []byte
	if statErr == nil {
		if !info.Mode().IsRegular() || info.Size() >= 32<<20 {
			return nil, ErrHistoryProtectionSnapshot
		}
		var err error
		damaged, err = os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if _, err = decodeHistoryRootCheckpoint(damaged, key, identity); err == nil {
			return damaged, nil
		}
	} else if !os.IsNotExist(statErr) {
		return nil, statErr
	}
	verified, ok := fallback[key]
	if !ok {
		return nil, ErrHistoryProtectionSnapshot
	}
	if _, err := decodeHistoryRootCheckpoint(verified, key, identity); err != nil {
		return nil, err
	}
	if statErr == nil {
		// Preserve exact damaged bytes before replacing only this optional
		// object with a hash-verified original committed checkpoint.
		backup := historyRootRecoveryObjectBackup{Schema: 1, Journal: name, Expected: key, Raw: damaged}
		data, err := json.Marshal(backup)
		if err != nil {
			return nil, err
		}
		hash := historyRootDigest(append(data, '\n'))
		if _, err = immutableHistoryRootJSON(filepath.Join(name+".recovery", "quarantine", hash+".json"), backup); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := atomicHistoryRootBytes(path, verified); err != nil {
		return nil, err
	}
	return verified, nil
}

// Surviving committed mutable evidence must independently belong to the union.
// Unknown/corrupt/foreign bytes are retained, not replaced by a convenient plan.
func validateRootRecoveryMutable(name, identity string, j historyRootJournal) error {
	var c historyRootCatalogue
	if raw, err := readHistoryRootJSON(name, &c); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		known := false
		for _, r := range j.Records {
			if reflect.DeepEqual(c, r.Catalogue) || string(raw) == string(r.LegacyCatalogue) {
				known = true
				break
			}
		}
		if !known {
			return ErrHistoryProtectionSnapshot
		}
	}
	var o historyRootOrigin
	if raw, err := readHistoryRootJSON(name+".origin", &o); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		known := false
		for hash, r := range j.Records {
			if o.Schema == r.Catalogue.Schema && o.IdentityHash == identity && o.Instance == r.Catalogue.Instance && o.Revision == r.Catalogue.Revision && o.Checkpoint == hash || string(raw) == string(r.LegacyOrigin) {
				known = true
				break
			}
		}
		if !known {
			return ErrHistoryProtectionSnapshot
		}
	}
	return nil
}

func (m *Manager) recoverHistoryRootJournal(ctx context.Context, name, other, identity string) error {
	if current, err := loadHistoryRootJournal(ctx, name, identity); err == nil && current.Tip != "" {
		return nil
	}
	if err := platform.CheckNoSymlinks(rootRecoveryPlans(name)); err != nil {
		return err
	}
	files, err := os.ReadDir(rootRecoveryPlans(name))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(files) > 100000 {
		return ErrHistoryProtectionSnapshot
	}
	current, err := readRootRecoveryRecords(ctx, name, identity)
	if err != nil {
		return err
	}
	fallback := map[string][]byte{}
	for hash, data := range current {
		fallback[hash] = data
	}
	if source, e := loadHistoryRootJournal(ctx, other, identity); e == nil && source.Tip != "" {
		supplement, e := readRootRecoveryRecords(ctx, other, identity)
		if e != nil {
			return e
		}
		for hash, data := range supplement {
			fallback[hash] = data
		}
	}
	var plans []historyRootRecoveryPlan
	raw := map[string][]byte{}
	total := 0
	for _, file := range files {
		if err = ctx.Err(); err != nil {
			return err
		}
		if strings.HasPrefix(file.Name(), ".state-") && file.Type().IsRegular() {
			continue
		}
		hash, ok := rootRecoveryHashFile(file.Name())
		if !ok {
			return ErrHistoryProtectionSnapshot
		}
		var plan historyRootRecoveryPlan
		data, e := readHistoryRootJSON(filepath.Join(rootRecoveryPlans(name), file.Name()), &plan)
		if e != nil {
			return e
		}
		total += len(data)
		if total > 128<<20 || historyRootDigest(data) != hash || plan.Schema != 1 || plan.Journal != name || plan.IdentityHash != identity || !validID(plan.Instance) || len(plan.Records) == 0 || len(plan.Records) > 100000 {
			return ErrHistoryProtectionSnapshot
		}
		planRaw := map[string][]byte{}
		for _, key := range plan.Records {
			if _, ok := rootRecoveryHashFile(key + ".json"); !ok {
				return ErrHistoryProtectionSnapshot
			}
			if _, duplicate := planRaw[key]; duplicate {
				return ErrHistoryProtectionSnapshot
			}
			object, e := loadRootRecoveryObject(ctx, name, key, identity, fallback)
			if e != nil {
				return e
			}
			planRaw[key] = object
			raw[key] = object
		}
		proof, order, e := rootRecoveryChain(planRaw, identity)
		if e != nil {
			return e
		}
		if proof.Tip != plan.Tip || order[0] != plan.Genesis || proof.Records[proof.Tip].Catalogue.Instance != plan.Instance || !reflect.DeepEqual(order, plan.Records) {
			return ErrHistoryProtectionSnapshot
		}
		plans = append(plans, plan)
	}
	if len(plans) == 0 {
		return nil
	} // Only unpublished temporary objects/plans; no journal was exposed.
	for hash, data := range fallback {
		raw[hash] = data
	}
	j, order, err := rootRecoveryChain(raw, identity)
	if err != nil {
		return err
	}
	c := j.Records[j.Tip].Catalogue
	if _, err = m.pendingHistoryRootOwners(ctx, c, j); err != nil {
		return err
	}
	for _, root := range c.Roots {
		if err = validateHistoryRootSourceReceipt(c, root.Owner); err != nil {
			return err
		}
		if err = validateHistoryRootReceiptGenesis(root.Owner, j); err != nil {
			return err
		}
	}
	if err = validateRootRecoveryMutable(name, identity, j); err != nil {
		return err
	}
	var anchor, head historyRootWitness
	_, anchorErr := readHistoryRootJSON(name+".anchor", &anchor)
	if e := anchorErr; !os.IsNotExist(e) {
		if e != nil {
			return e
		}
		if !validRootWitness(anchor, j.Records[order[0]].Catalogue, order[0]) {
			return ErrHistoryProtectionSnapshot
		}
	}
	if _, e := readHistoryRootJSON(name+".head", &head); !os.IsNotExist(e) {
		if e != nil {
			return e
		}
		r, ok := j.Records[head.Checkpoint]
		if !ok || !validRootWitness(head, r.Catalogue, head.Checkpoint) {
			return ErrHistoryProtectionSnapshot
		}
	}
	for _, hash := range order {
		if err = ctx.Err(); err != nil {
			return err
		}
		if _, err = immutableHistoryRootBytes(filepath.Join(name+".checkpoints", hash+".json"), raw[hash]); err != nil {
			return err
		}
	}
	first := j.Records[order[0]].Catalogue
	if os.IsNotExist(anchorErr) {
		if _, err = immutableHistoryRootJSON(name+".anchor", historyRootWitness{Schema: 1, IdentityHash: identity, Instance: first.Instance, Revision: first.Revision, Checkpoint: order[0]}); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = atomicJSON(name+".head", historyRootWitness{Schema: 1, IdentityHash: identity, Instance: c.Instance, Revision: c.Revision, Checkpoint: j.Tip}); err != nil {
		return err
	}
	return nil
}
