package markdown

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

type Simulation struct {
	Converged    bool     `json:"converged"`
	Steps        int      `json:"steps"`
	VirtualNodes int      `json:"virtual_nodes"`
	TargetHash   string   `json:"target_hash"`
	Kinds        []string `json:"kinds"`
}

func (c *Codec) Simulate(desired []byte, baseline, current model.DocView) (report Simulation, err error) {
	report.Kinds = []string{}
	seenKinds := map[string]bool{}
	seenViews := map[string]bool{}
	report.TargetHash = digest(string(desired))
	for step := 0; step < 1000; step++ {
		if c.Matches(desired, current) {
			report.Converged = true
			return report, nil
		}
		fingerprint := digest(string(current.XML))
		if seenViews[fingerprint] {
			return report, unsupported("simulation cannot converge")
		}
		seenViews[fingerprint] = true
		plan, planErr := c.PlanAI(current.Markdown, desired, baseline, current)
		if planErr != nil {
			return report, planErr
		}
		if plan.ConflictReason != "" || len(plan.Operations) == 0 {
			return report, unsupported("simulation has no safe plan")
		}
		op, planErr := c.ProjectHash(plan.Operations[0], current)
		if planErr != nil {
			return report, planErr
		}
		if !seenKinds[op.Kind] {
			seenKinds[op.Kind] = true
			report.Kinds = append(report.Kinds, op.Kind)
		}
		xmlBody, added, applyErr := simulateOperation(current, op, step)
		if applyErr != nil {
			return report, applyErr
		}
		report.VirtualNodes += added
		if report.VirtualNodes > 256 {
			return report, unsupported("simulation node limit")
		}
		version := current.ProjectionVersion
		if version == 2 && HasYAMLFrontMatterXML(xmlBody) {
			version = 3
		}
		after, decodeErr := c.Decode(xmlBody, current.Revision, Options{ProjectionVersion: version, SourceURL: current.SourceURL, ReferenceMap: current.ReferenceMap})
		if decodeErr != nil {
			return report, decodeErr
		}
		if verifyErr := c.Verify(current, after, op); verifyErr != nil {
			return report, verifyErr
		}
		current = after
		baseline = after
		report.Steps++
	}
	return report, unsupported("simulation operation limit")
}
func simulateOperation(before model.DocView, op model.Operation, step int) ([]byte, int, error) {
	var payload model.OperationPayload
	if json.Unmarshal(op.Payload, &payload) != nil {
		return nil, 0, model.ErrUnsupportedContent
	}
	var replacement []byte
	count := 0
	if op.Kind != model.OperationBlockDelete {
		nodes, err := parseXML([]byte(payload.XML))
		if err != nil {
			return nil, 0, err
		}
		var assign func(*xnode)
		assign = func(n *xnode) {
			switch n.tag {
			case "p", "h1", "h2", "h3", "h4", "h5", "h6", "pre", "li", "table", "blockquote":
				if n.attr("id") == "" {
					count++
					n.attrs = append(n.attrs, xml.Attr{Name: xml.Name{Local: "id"}, Value: fmt.Sprintf("ai_sim_%d_%d", step, count)})
				}
			}
			for _, child := range n.kids {
				assign(child)
			}
		}
		for _, node := range nodes {
			assign(node)
			replacement = append(replacement, []byte(serializeSimulation(node))...)
		}
	}
	if payload.CreateListLoss != nil {
		prefix, suffix, _, valid := createLossStep(before, op, payload)
		if !valid {
			return nil, 0, model.ErrUnsupportedContent
		}
		var out bytes.Buffer
		out.Write(prefix)
		out.Write(replacement)
		out.Write(suffix)
		return out.Bytes(), count, nil
	}
	nodes, err := parseXML(before.XML)
	if err != nil {
		return nil, 0, err
	}
	start, end := -1, -1
	matches := 0
	var walk func([]*xnode, *xnode)
	walk = func(nodes []*xnode, parent *xnode) {
		for _, n := range nodes {
			if n.attr("id") == op.BlockID && op.Kind != model.OperationBlockInsertAfter {
				matches++
				start = n.start
				end = n.end
			}
			if n.attr("id") == op.AfterBlockID && op.Kind == model.OperationBlockInsertAfter {
				matches++
				start = n.end
				end = n.end
				if n.tag == "li" && parent != nil && (parent.tag == "ul" || parent.tag == "ol") {
					start = parent.end
					end = parent.end
				}
			}
			walk(n.kids, n)
		}
	}
	walk(nodes, nil)
	if op.Kind == model.OperationBlockInsertAfter && op.AfterBlockID == "0" {
		start = 0
		end = 0
		matches = 1
		for _, n := range nodes {
			if n.tag == "title" {
				start = n.end
				end = n.end
				break
			}
		}
	}
	if matches != 1 || start < 0 || end < start || end > len(before.XML) {
		return nil, 0, model.ErrUnsupportedContent
	}
	var out bytes.Buffer
	out.Write(before.XML[:start])
	out.Write(replacement)
	out.Write(before.XML[end:])
	return out.Bytes(), count, nil
}

// Normal mutation serialization intentionally strips remote identities. The
// private simulator must retain its own temporary identities for verification.
func serializeSimulation(n *xnode) string {
	if n.tag == "" {
		return esc(n.text)
	}
	var out strings.Builder
	out.WriteString("<" + n.tag)
	for _, a := range n.attrs {
		out.WriteString(" " + a.Name.Local + "=\"" + esc(a.Value) + "\"")
	}
	if len(n.kids) == 0 && (n.tag == "br" || n.tag == "hr" || n.tag == "col" || n.tag == "img") {
		out.WriteString("/>")
		return out.String()
	}
	out.WriteString(">")
	for _, child := range n.kids {
		out.WriteString(serializeSimulation(child))
	}
	out.WriteString("</" + n.tag + ">")
	return out.String()
}
