package markdown

import "github.com/rclone/rclone/internal/bridge/model"

// Codec carries task-owned rules through the complete conversion/plan chain.
// No method changes the process-global startup snapshot.
type Codec struct {
	rules  *ConversionRules
	bundle RuleBundle
}

// Compatibility entry points capture the existing startup rules once per call.
func defaultCodec() *Codec { return &Codec{rules: currentConversionRules()} }

func (c *Codec) Normalize(source []byte) ([]byte, error) { return c.NormalizeForMerge(source) }
func (c *Codec) Equivalent(a, b []byte) bool             { return c.EquivalentForSync(a, b) }
func (c *Codec) Decode(xml []byte, revision string, opt Options) (model.DocView, error) {
	if opt.ProjectionVersion == 0 {
		if HasYAMLFrontMatterXML(xml) {
			opt.ProjectionVersion = 3
		} else {
			opt.ProjectionVersion = c.bundle.ProjectionVersion
		}
	}
	return c.DecodeWithOptions(xml, revision, opt)
}
func (c *Codec) PlanMerged(desired []byte, baseline, current model.DocView) (model.MergeResult, error) {
	normalized, err := c.Normalize(desired)
	if err != nil {
		return model.MergeResult{}, err
	}
	return c.PlanMergedStepWithBase(normalized, baseline, current)
}
func (c *Codec) PlanAI(base, desired []byte, baseline, current model.DocView) (model.MergeResult, error) {
	// AI intent uses only safe automatic mapping. It never borrows explicit
	// human permission to remove rich or ambiguously identified objects.
	normalized, err := c.Normalize(desired)
	if err != nil {
		return model.MergeResult{}, err
	}
	return c.PlanMergedStepWithBase(normalized, baseline, current)
}
func (c *Codec) ProjectHash(op model.Operation, before model.DocView) (model.Operation, error) {
	return c.ProjectOperationHash(op, before)
}
func (c *Codec) Verify(before, after model.DocView, op model.Operation) error {
	return VerifyOperation(before, after, op)
}
func (c *Codec) Matches(intent []byte, remote model.DocView) bool {
	return c.MatchesEncodedIntent(intent, remote)
}
