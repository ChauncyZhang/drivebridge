package model

// AIBundleRef identifies immutable conversion semantics, independently of the
// currently active rules. References must remain readable until their jobs end.
type AIBundleRef struct {
	ID                string `json:"id"`
	CodecVersion      uint32 `json:"codec_version"`
	ProjectionVersion int    `json:"projection_version"`
}
