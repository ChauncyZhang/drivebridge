package markdown

import "bytes"

const CreateListContinuation = "create_list_continuation"

// ValidateCreateXML guards a layout that the Feishu document creation route
// loses on import. Existing document edits use their independent operation
// verification.
func ValidateCreateXML(body []byte) error {
	if !bytes.Contains(body, []byte("<ol")) {
		return nil
	}
	roots, err := parseXML(body)
	if err != nil {
		return err
	}
	for _, n := range roots {
		if dropsOrderedListContinuation(n) {
			return unsupported(CreateListContinuation)
		}
	}
	return nil
}

func dropsOrderedListContinuation(n *xnode) bool {
	if n.tag == "ol" {
		for _, item := range n.kids {
			if item.tag != "li" {
				continue
			}
			sawCode := false
			for _, child := range item.kids {
				if child.tag == "p" && sawCode {
					return true
				}
				sawCode = sawCode || child.tag == "pre"
			}
		}
	}
	for _, child := range n.kids {
		if dropsOrderedListContinuation(child) {
			return true
		}
	}
	return false
}
