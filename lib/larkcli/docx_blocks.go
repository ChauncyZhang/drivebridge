package larkcli

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
)

const (
	docxPageBlock    = 1
	docxOrderedBlock = 13
	docxCodeBlock    = 14
)

type docxNativeBlock struct {
	ID       string   `json:"block_id"`
	Parent   string   `json:"parent_id"`
	Type     int      `json:"block_type"`
	Children []string `json:"children"`
}

type docxNativeBlockPage struct {
	Items    []docxNativeBlock `json:"items"`
	HasMore  *bool             `json:"has_more"`
	NextPage string            `json:"page_token"`
}

// ConfirmOrderedSibling checks the provider's native page children at the
// requested document revision. Grouped XML alone is not native index evidence.
func (d *Docx) ConfirmOrderedSibling(ctx context.Context, token, revision, after, next string) error {
	rev, err := revisionArg(revision, false)
	if err != nil || d.runner == nil || token == "" || after == "" || token == after || after == next {
		return ErrProtocol
	}
	path := "/open-apis/docx/v1/documents/" + url.PathEscape(token) + "/blocks"
	params := struct {
		Revision json.Number `json:"document_revision_id"`
		PageSize int         `json:"page_size"`
		Page     string      `json:"page_token,omitempty"`
	}{Revision: json.Number(rev), PageSize: 500}
	blocks := map[string]docxNativeBlock{}
	seenPages := map[string]bool{}
	for {
		raw, err := json.Marshal(params)
		if err != nil {
			return err
		}
		result, err := d.runner.Run(ctx, Request{Args: []string{"api", "GET", path, "--params", string(raw)}})
		if err != nil {
			return err
		}
		var page docxNativeBlockPage
		if singleJSON(result.Data, &page) != nil || len(result.Warnings) != 0 || page.HasMore == nil || page.Items == nil {
			return ErrProtocol
		}
		for _, block := range page.Items {
			if block.ID == "" || block.Type <= 0 || blocks[block.ID].ID != "" {
				return ErrProtocol
			}
			blocks[block.ID] = block
		}
		if !*page.HasMore {
			break
		}
		if page.NextPage == "" || len(page.Items) == 0 || seenPages[page.NextPage] {
			return ErrProtocol
		}
		seenPages[page.NextPage] = true
		params.Page = page.NextPage
	}
	root := blocks[token]
	anchor := blocks[after]
	if root.Type != docxPageBlock || root.Parent != "" || anchor.Type != docxOrderedBlock || anchor.Parent != token {
		return ErrIdentity
	}
	seenChildren := map[string]bool{}
	for _, id := range root.Children {
		if id == "" || seenChildren[id] || blocks[id].Parent != token {
			return ErrProtocol
		}
		seenChildren[id] = true
	}
	at := slices.Index(root.Children, after)
	if at < 0 || next == "" && at+1 != len(root.Children) ||
		next != "" && (at+1 >= len(root.Children) || root.Children[at+1] != next) {
		return ErrIdentity
	}
	if len(anchor.Children) == 0 {
		return ErrIdentity
	}
	code := blocks[anchor.Children[len(anchor.Children)-1]]
	if code.Type != docxCodeBlock || code.Parent != after {
		return ErrIdentity
	}
	return nil
}
