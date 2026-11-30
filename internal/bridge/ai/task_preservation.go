package ai

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
)

var taskJSONFields = func() []string {
	typ := reflect.TypeOf(Task{})
	var fields []string
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		name := strings.Split(field.Tag.Get("json"), ",")[0]
		if field.PkgPath != "" || name == "-" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		fields = append(fields, name)
	}
	return fields
}()

// Understood fields may be replaced or removed by their owner. Unknown original
// metadata stays as raw JSON, including integers larger than float64 precision.
func preserveTaskMetadata(original, proposed []byte) ([]byte, error) {
	if len(original) == 0 {
		return proposed, nil
	}
	var before, after map[string]json.RawMessage
	if err := json.Unmarshal(original, &before); err != nil {
		return nil, errors.Join(ErrEvidenceIntegrity, err)
	}
	if err := json.Unmarshal(proposed, &after); err != nil {
		return nil, err
	}
	if before == nil || after == nil {
		return nil, ErrEvidenceIntegrity
	}
	for _, field := range taskJSONFields {
		delete(before, field)
	}
	for field, value := range after {
		before[field] = value
	}
	return json.Marshal(before)
}
