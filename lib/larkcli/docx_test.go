package larkcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
)

func handleDocxProcess(s string, args []string, emit func(string)) bool {
	switch s {
	case "doc-list-sibling", "doc-list-sibling-at-end", "doc-list-sibling-two-pages", "doc-list-sibling-incomplete", "doc-list-sibling-foreign", "doc-list-sibling-not-adjacent":
		if len(args) < 3 || args[0] != "api" || args[1] != "GET" || args[2] != "/open-apis/docx/v1/documents/doc/blocks" {
			os.Exit(2)
		}
		var params struct {
			Revision int    `json:"document_revision_id"`
			PageSize int    `json:"page_size"`
			Page     string `json:"page_token"`
		}
		if json.Unmarshal([]byte(arg(args, "--params")), &params) != nil || params.Revision != 17 || params.PageSize < 1 {
			os.Exit(2)
		}
		const root = `{"block_id":"doc","block_type":1,"children":["anchor","next"]}`
		const anchor = `{"block_id":"anchor","parent_id":"doc","block_type":13,"children":["code"]}`
		const code = `{"block_id":"code","parent_id":"anchor","block_type":14}`
		const next = `{"block_id":"next","parent_id":"doc","block_type":13}`
		items := []string{root, anchor, code, next}
		switch s {
		case "doc-list-sibling-at-end":
			items[0] = strings.Replace(root, `["anchor","next"]`, `["anchor"]`, 1)
			items = items[:3]
		case "doc-list-sibling-two-pages":
			switch params.Page {
			case "":
				emit(`{"has_more":true,"page_token":"remaining","items":[` + root + "," + anchor + "]}")
			case "remaining":
				emit(`{"has_more":false,"items":[` + code + "," + next + "]}")
			default:
				os.Exit(2)
			}
			return true
		case "doc-list-sibling-incomplete":
			emit(`{"has_more":true,"items":[` + root + "]}")
			return true
		case "doc-list-sibling-foreign":
			items[3] = strings.Replace(next, `"parent_id":"doc"`, `"parent_id":"foreign"`, 1)
		case "doc-list-sibling-not-adjacent":
			items[0] = strings.Replace(root, `["anchor","next"]`, `["anchor","other","next"]`, 1)
			items = append(items, `{"block_id":"other","parent_id":"doc","block_type":2}`)
		}
		emit(`{"has_more":false,"items":[` + strings.Join(items, ",") + "]}")
	case "doc-fetch":
		if arg(args, "--doc-format") != "xml" || arg(args, "--detail") != "full" || arg(args, "--scope") != "full" {
			os.Exit(2)
		}
		emit(`{"document":{"document_id":"doc","revision_id":3,"content":"<p>nonempty</p>","url":"https://example.invalid/doc","reference_map":{"r":1}},"warnings":[]}`)
	case "doc-create":
		b, _ := io.ReadAll(os.Stdin)
		if string(b) != "<p>create</p>" || arg(args, "--content") != "-" {
			os.Exit(2)
		}
		emit(`{"document":{"document_id":"newdoc","revision_id":1,"url":"https://example.invalid/newdoc"}}`)

	case "doc-create-partial":
		fmt.Print(`{"ok":false,"identity":"user","data":{"result":"failed","warnings":["partial"]}}`)
		os.Exit(1)
	case "doc-create-identity":
		fmt.Print(`{"ok":true,"identity":"tenant","data":{"document":{"document_id":"candidate","revision_id":3,"url":"https://example.invalid/candidate"},"warnings":["untrusted"]}}`)
	case "doc-create-bad-warning":
		emit(`{"document":{"document_id":"candidate","revision_id":3,"url":"https://example.invalid/candidate"},"warnings":7}`)
	case "doc-create-bad-revision":
		emit(`{"document":{"document_id":"candidate","revision_id":"bad"}}`)
	case "doc-flat":
		emit(`{"document_id":"doc","revision_id":3,"content":"bad"}`)
	case "doc-missing":
		emit(`{"document":{"document_id":"doc","revision_id":3}}`)
	case "doc-empty":
		emit(`{"document":{"document_id":"doc","revision_id":3,"content":""}}`)
	case "doc-wrong":
		emit(`{"document":{"document_id":"other","revision_id":3,"content":"x"}}`)
	case "doc-apply":
		b, _ := io.ReadAll(os.Stdin)
		if string(b) != "<p>replacement</p>" || arg(args, "--content") != "-" || arg(args, "--command") != "block_replace" || arg(args, "--block-id") != "block" || arg(args, "--revision-id") != "3" || strings.Contains(strings.Join(args, " "), "client-token") {
			os.Exit(2)
		}
		emit(`{"result":"success","document":{"document_id":"doc","revision_id":4}}`)
	default:
		return false
	}
	return true
}

func TestDocxConfirmsOrderedSiblingAtExactRevision(t *testing.T) {
	for _, tc := range []struct {
		scenario, next string
		ok             bool
	}{
		{"doc-list-sibling", "next", true},
		{"doc-list-sibling-at-end", "", true},
		{"doc-list-sibling-two-pages", "next", true},
		{"doc-list-sibling", "", false},
		{"doc-list-sibling-incomplete", "next", false},
		{"doc-list-sibling-foreign", "next", false},
		{"doc-list-sibling-not-adjacent", "next", false},
	} {
		t.Run(tc.scenario+" "+tc.next, func(t *testing.T) {
			docx := NewDocx(NewDirect(testExecutable(t, tc.scenario)))
			err := docx.ConfirmOrderedSibling(context.Background(), "doc", "17", "anchor", tc.next)
			if (err == nil) != tc.ok {
				t.Fatal("unexpected block evidence", err)
			}
		})
	}
	if err := NewDocx(nil).ConfirmOrderedSibling(context.Background(), "doc", "", "anchor", "next"); !errors.Is(err, ErrProtocol) {
		t.Fatal("accepted an unpinned request", err)
	}
}
func TestDocxNestedContentAndID(t *testing.T) {
	d := NewDocx(NewDirect(testExecutable(t, "doc-fetch")))
	doc, err := d.Fetch(context.Background(), "doc", "")
	if err != nil || string(doc.XML) != "<p>nonempty</p>" || doc.Token != "doc" || doc.Revision != "3" || len(doc.ReferenceMap) == 0 {
		t.Fatalf("%+v %v", doc, err)
	}
	created, err := NewDocx(NewDirect(testExecutable(t, "doc-create"))).Create(context.Background(), "folder", "title", []byte("<p>create</p>"))
	if err != nil || created.Token != "newdoc" || created.Revision != "1" || created.SourceURL != "https://example.invalid/newdoc" {
		t.Fatalf("%+v %v", created, err)
	}
}
func TestDocxMissingRequiredFieldsRejected(t *testing.T) {
	for _, s := range []string{"doc-flat", "doc-missing", "doc-wrong"} {
		_, err := NewDocx(NewDirect(testExecutable(t, s))).Fetch(context.Background(), "doc", "")
		if err == nil {
			t.Fatal(s)
		}
	}
	doc, err := NewDocx(NewDirect(testExecutable(t, "doc-empty"))).Fetch(context.Background(), "doc", "")
	if err != nil || len(doc.XML) != 0 {
		t.Fatalf("%+v %v", doc, err)
	}
}
func TestDocxOneMutationAndUnknownNotReplayed(t *testing.T) {
	d := NewDocx(NewDirect(testExecutable(t, "doc-apply")))
	result, err := d.Apply(context.Background(), "doc", "3", DocMutation{Kind: "block_replace", BlockID: "block", XML: "<p>replacement</p>"})
	if err != nil || result.Result != "success" {
		t.Fatalf("%+v %v", result, err)
	}
	_, err = NewDocx(NewDirect(testExecutable(t, "partial"))).Apply(context.Background(), "doc", "3", DocMutation{Kind: "block_replace", BlockID: "block", XML: "x"})
	if !errors.Is(err, ErrUnknownResult) {
		t.Fatalf("%v", err)
	}
	_, err = d.Apply(context.Background(), "doc", "0", DocMutation{Kind: "block_replace", BlockID: "block", XML: "x"})
	if err == nil {
		t.Fatal("revision zero accepted")
	}
}

func TestDocxRequiredFieldTypes(t *testing.T) {
	for _, body := range []string{`{"document":{"document_id":"doc","content":"x"}}`, `{"document":{"revision_id":1,"content":"x"}}`, `{"document":{"document_id":"doc","revision_id":0,"content":"x"}}`, `{"document":{"document_id":"doc","revision_id":"1","content":"x"}}`, `{"document":{"document_id":"doc","revision_id":1,"content":null}}`, `{"document":{"document_id":"doc","revision_id":1,"content":7}}`} {
		if _, err := decodeDocument([]byte(body), true); err == nil {
			t.Fatal("required field accepted", body)
		}
	}
}

func TestDocxCreatePreservesEvidenceOnUnknown(t *testing.T) {
	for _, scenario := range []string{"doc-create-partial", "doc-create-identity", "doc-create-bad-warning", "doc-create-bad-revision"} {
		t.Run(scenario, func(t *testing.T) {
			doc, err := NewDocx(NewDirect(testExecutable(t, scenario))).Create(context.Background(), "folder", "title", []byte("x"))
			if !errors.Is(err, ErrUnknownResult) {
				t.Fatal("unknown lost", err)
			}
			if len(doc.Data) == 0 {
				t.Fatal("creation evidence lost")
			}
			if scenario == "doc-create-partial" {
				if doc.Result != "failed" || len(doc.Warnings) != 1 || doc.Warnings[0] != "partial" || doc.Token != "" || doc.Revision != "" {
					t.Fatal("partial evidence lost or fabricated", doc)
				}
			} else {
				if doc.Token != "candidate" {
					t.Fatal("valid identity discarded", doc)
				}
				if scenario == "doc-create-bad-revision" {
					if doc.Revision != "" {
						t.Fatal("invalid revision accepted")
					}
				} else if doc.Revision != "3" {
					t.Fatal("valid revision discarded", doc)
				}
				if scenario != "doc-create-bad-revision" && doc.SourceURL != "https://example.invalid/candidate" {
					t.Fatal("valid URL discarded")
				}
				if scenario == "doc-create-identity" && !errors.Is(err, ErrIdentity) {
					t.Fatal("identity error discarded", err)
				}
			}
		})
	}
}
