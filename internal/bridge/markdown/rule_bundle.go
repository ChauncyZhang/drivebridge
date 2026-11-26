package markdown

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/rclone/rclone/internal/bridge/model"
)

// RuleBundle is a serializable, immutable description of conversion semantics.
// NewCodec validates and copies Rules; changing this input cannot alter a codec.
type RuleBundle struct {
	ID                string                `json:"id,omitempty"`
	CodecVersion      uint32                `json:"codec_version"`
	ProjectionVersion int                   `json:"projection_version"`
	Rules             json.RawMessage       `json:"rules"`
	Learned           []model.AILearnedRule `json:"learned,omitempty"`
}

func NewCodec(bundle RuleBundle) (*Codec, error) {
	if bundle.CodecVersion == 0 {
		bundle.CodecVersion = 1
	}
	if bundle.ProjectionVersion == 0 {
		bundle.ProjectionVersion = 2
	}
	if bundle.CodecVersion != 1 || bundle.ProjectionVersion < 1 || bundle.ProjectionVersion > 3 {
		return nil, errors.New("unsupported codec or projection version")
	}
	for _, rule := range bundle.Learned {
		if err := ValidateLearnedRule(rule); err != nil {
			return nil, err
		}
	}
	if len(bundle.Learned) > 0 {
		raw, err := json.Marshal(bundle.Learned)
		if err != nil {
			return nil, err
		}
		var copy []model.AILearnedRule
		if err = json.Unmarshal(raw, &copy); err != nil {
			return nil, err
		}
		bundle.Learned = copy
	}
	raw := bundle.Rules
	if len(raw) == 0 {
		raw = DefaultConversionRulesJSON()
	}
	rules, err := PureParseConversionRules(raw)
	if err != nil {
		return nil, err
	}
	bundle.Rules = rules.EffectiveDocumentJSON()
	claimed := bundle.ID
	bundle.ID = ""
	canonical, err := json.Marshal(bundle)
	if err != nil {
		return nil, err
	}
	bundle.ID = digest(string(canonical))
	if claimed != "" && claimed != bundle.ID {
		return nil, errors.New("rule bundle integrity mismatch")
	}
	return &Codec{rules: rules, bundle: bundle}, nil
}

func (c *Codec) Ref() model.AIBundleRef {
	return model.AIBundleRef{ID: c.bundle.ID, CodecVersion: c.bundle.CodecVersion, ProjectionVersion: c.bundle.ProjectionVersion}
}

func (c *Codec) Bundle() RuleBundle {
	b := c.bundle
	b.Rules = bytes.Clone(b.Rules)
	if len(b.Learned) > 0 {
		raw, _ := json.Marshal(b.Learned)
		var copied []model.AILearnedRule
		_ = json.Unmarshal(raw, &copied)
		b.Learned = copied
	}
	return b
}

// Artifact is the canonical body addressed by Ref().ID, without a self-hash.
func (c *Codec) Artifact() []byte { b := c.Bundle(); b.ID = ""; raw, _ := json.Marshal(b); return raw }
func StartupRuleBundle() RuleBundle {
	return RuleBundle{CodecVersion: 1, ProjectionVersion: 2, Rules: currentConversionRules().EffectiveDocumentJSON()}
}
