package markdown

import (
	"bytes"
	"encoding/xml"
	"slices"
	"strconv"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

type CreateLossInsertion struct {
	AfterID      string
	NextID       string
	ParagraphXML string
}

type CreateListLossProof struct {
	Desired    []byte
	Insertions []CreateLossInsertion
}

// ProveCreateListLoss recognizes only missing terminal paragraphs after code.
// The caller supplies two independently read views of the original resource.
// The result describes the missing content and anchors; it authorizes no write.
func (c *Codec) ProveCreateListLoss(source []byte, creation, current model.DocView) (CreateListLossProof, error) {
	var noProof CreateListLossProof
	if creation.Revision == "" || creation.Revision != current.Revision ||
		!bytes.Equal(creation.XML, current.XML) || !bytes.Equal(creation.ReferenceMap, current.ReferenceMap) {
		return noProof, model.ErrVersionChanged
	}
	source, err := c.Normalize(source)
	if err != nil {
		return noProof, err
	}
	desired, err := c.ReplayCreateListContinuation(source)
	if err != nil {
		return noProof, err
	}
	if bytes.Equal(source, desired) {
		return noProof, model.ErrUnsupportedContent
	}
	encoded, err := c.Encode(source)
	if err != nil {
		return noProof, err
	}
	projected, removed, err := expectedCreationListLoss(encoded)
	if err != nil {
		return noProof, err
	}
	options := Options{ProjectionVersion: current.ProjectionVersion}
	expected, err := c.Decode(projected, "", options)
	if err != nil {
		return noProof, err
	}
	actual, err := c.Decode(current.XML, current.Revision, options)
	if err != nil {
		return noProof, err
	}
	if len(expected.Blocks) != len(actual.Blocks) || !slices.Equal(expected.Assets, actual.Assets) {
		return noProof, model.ErrUnsupportedContent
	}
	var inserts []CreateLossInsertion
	for i, before := range expected.Blocks {
		seen := actual.Blocks[i]
		if before.Kind != seen.Kind || before.Hash != seen.Hash {
			return noProof, model.ErrUnsupportedContent
		}
		paragraphs, missing := removed[before.RemoteID]
		if !missing {
			continue
		}
		if seen.Kind != "ol/li" || seen.RemoteID == "" || seen.Opaque {
			return noProof, model.ErrUnsupportedContent
		}
		next := ""
		if i+1 < len(actual.Blocks) {
			next = actual.Blocks[i+1].RemoteID
			if next == "" {
				return noProof, model.ErrUnsupportedContent
			}
		}
		inserts = append(inserts, CreateLossInsertion{AfterID: seen.RemoteID, NextID: next, ParagraphXML: paragraphs})
	}
	if len(inserts) == 0 || len(inserts) != len(removed) {
		return noProof, model.ErrUnsupportedContent
	}
	return CreateListLossProof{Desired: desired, Insertions: inserts}, nil
}

func expectedCreationListLoss(encoded []byte) ([]byte, map[string]string, error) {
	roots, err := parseXML(encoded)
	if err != nil {
		return nil, nil, err
	}
	removed := map[string]string{}
	var out bytes.Buffer
	position := 0
	for _, root := range roots {
		if root.tag != "ol" || !simpleList(root) {
			continue
		}
		for _, item := range elements(root) {
			trailing := listParagraphsAfterCode(item.kids)
			if len(trailing) == 0 {
				continue
			}
			id := "drivebridge_create_loss_" + strconv.Itoa(len(removed)+1)
			var paragraphs strings.Builder
			for _, p := range trailing {
				paragraphs.WriteString(serialize(p))
			}
			removed[id] = paragraphs.String()
			without := *item
			without.kids = without.kids[:len(without.kids)-len(trailing)]
			without.attrs = append(slices.Clone(item.attrs), xml.Attr{Name: xml.Name{Local: "id"}, Value: id})
			out.Write(encoded[position:item.start])
			out.WriteString(serializeSimulation(&without))
			position = item.end
		}
	}
	out.Write(encoded[position:])
	return out.Bytes(), removed, nil
}
