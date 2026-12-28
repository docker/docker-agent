package js

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestExpressionText(t *testing.T) {
	t.Parallel()

	for text, want := range map[string]string{
		"static":                               "",
		"${a}":                                 "a\n",
		"<https://${env.HOST}/headers>; rel=x": "env.HOST\n",
		`${a} and ${({b: "}"}).b} tail`:        "a\n({b: \"}\"}).b\n",
		"${a":                                  "a",
		// The engine may end these elsewhere: the rest of the text counts.
		`${/}/.test(x)} || h}`:  `/}/.test(x)} || h}`,
		"${`}`} || h}":          "`}`} || h}",
		`${"\"}" + h} tail`:     `"\"}" + h} tail`,
		"${a <!-- }\n|| h} end": "a <!-- }\n|| h} end",
		"${x} ${a /* } */ + h}": "x\na /* } */ + h}",
	} {
		assert.Equal(t, want, ExpressionText(text), text)
	}
}
