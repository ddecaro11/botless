//go:build !darwin

package ondevice

import "github.com/ddecaro11/botless/core/llm"

// AppleAvailable says whether the model of Apple Intelligence can be used.
func AppleAvailable() bool { return false }

func appleModel() llm.Client { return nil }
