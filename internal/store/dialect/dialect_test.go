package dialect

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestClass_String(t *testing.T) {
	if Other.String() != "Other" || TxAborted.String() != "TxAborted" || Class(99).String() != "Class(invalid)" {
		t.Error("Class.String")
	}
}

func TestClassifyGo(t *testing.T) {
	if c, ok := ClassifyGo(fmt.Errorf("x: %w", context.DeadlineExceeded)); !ok || c != Other {
		t.Errorf("deadline: %v %v", c, ok)
	}
	if _, ok := ClassifyGo(errors.New("x")); ok {
		t.Error("plain error classified")
	}
}

func TestDescribe_TrustsOnlyTheOutermost(t *testing.T) {
	inner := Describe("op", errors.New("SECRET-driver"), "", LostConnection)
	for name, err := range map[string]error{
		"wrapped": fmt.Errorf("SECRET-outer: %w", inner),
		"joined":  errors.Join(errors.New("SECRET-outer"), inner),
	} {
		got := Describe("op2", err, "", LostConnection)
		if strings.Contains(got.Error(), "SECRET") {
			t.Errorf("%s: %q holds outer or driver text", name, got)
		}
		if !errors.Is(got, inner) {
			t.Errorf("%s: the cause is lost", name)
		}
	}
	if Describe("op2", inner, "", Other) != inner { //nolint:errorlint // the outermost described error is reused
		t.Error("an outermost described error was described again")
	}
}
