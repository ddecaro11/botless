package app

import (
	"encoding/json"
	"errors"

	"botless/client/internal/api"

	"github.com/ddecaro11/botless/core/process"
	"github.com/ddecaro11/botless/core/summary"
)

func entry(word string, replaces []string) process.Entry {
	return process.Entry{Word: word, Replaces: replaces}
}

func customTemplate(b json.RawMessage) (summary.Template, bool) {
	var t summary.Template
	return t, json.Unmarshal(b, &t) == nil && !t.BuiltIn && t.ID != ""
}

func asAPI(err error, e **api.Error) bool { return errors.As(err, e) }
