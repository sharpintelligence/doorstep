package core

import (
	"errors"
	"fmt"
)

const MaxTokenName = 63

var ErrInvalidTokenName = errors.New("invalid token name")

func ValidateTokenName(name string) error {
	if name == "" || len(name) > MaxTokenName {
		return fmt.Errorf("%w: %q must be 1 to %d characters", ErrInvalidTokenName, name, MaxTokenName)
	}
	for i, r := range name {
		lowerAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if !lowerAlnum && (i == 0 || (r != '.' && r != '_' && r != '-')) {
			return fmt.Errorf("%w: %q must be lowercase letters, digits, '.', '_' and '-', starting with a letter or digit", ErrInvalidTokenName, name)
		}
	}
	return nil
}
