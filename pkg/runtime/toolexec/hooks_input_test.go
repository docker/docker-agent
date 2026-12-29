package toolexec

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/permissions"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestParseToolInput_EmptyString(t *testing.T) {
	t.Parallel()
	assert.Nil(t, ParseToolInput(""))
}

func TestParseToolInput_InvalidJSON(t *testing.T) {
	t.Parallel()
	assert.Nil(t, ParseToolInput("{not json"))
}

func TestParseToolInput_ValidJSON(t *testing.T) {
	t.Parallel()
	got := ParseToolInput(`{"path":"a.txt","mode":"r"}`)
	assert.Equal(t, map[string]any{"path": "a.txt", "mode": "r"}, got)
}

func TestParseToolInput_EmptyObject(t *testing.T) {
	t.Parallel()
	got := ParseToolInput(`{}`)
	assert.Equal(t, map[string]any{}, got)
}

func TestParseToolInput_NumericPermissionMatching(t *testing.T) {
	t.Parallel()
	checker := permissions.NewCheckerFromRules(nil, nil, []string{"demo:id=7"})
	for _, raw := range []string{`{"id":7}`, `{"id":7.0}`, `{"id":7e0}`} {
		assert.Equal(t, permissions.Deny, checker.CheckWithArgs("demo", ParseToolInput(raw)), "input=%s", raw)
	}

	largeChecker := permissions.NewCheckerFromRules(nil, nil, []string{"demo:id=9007199254740993"})
	assert.Equal(t, permissions.Deny, largeChecker.CheckWithArgs("demo", ParseToolInput(`{"id":9007199254740993}`)))
	assert.Equal(t, permissions.Deny, largeChecker.CheckWithArgs("demo", ParseToolInput(`{"id":9007199254740993.0}`)))
	assert.Equal(t, permissions.Ask, largeChecker.CheckWithArgs("demo", ParseToolInput(`{"id":9007199254740992}`)))
	assert.Equal(t, permissions.Ask, largeChecker.CheckWithArgs("demo", ParseToolInput(`{"id":9007199254740994}`)))

	sciChecker := permissions.NewCheckerFromRules(nil, nil, []string{"demo:id=1e+20"})
	assert.Equal(t, permissions.Deny, sciChecker.CheckWithArgs("demo", ParseToolInput(`{"id":1e20}`)))
	assert.Equal(t, permissions.Deny, sciChecker.CheckWithArgs("demo", ParseToolInput(`{"id":100000000000000000000}`)))
	assert.Equal(t, permissions.Ask, sciChecker.CheckWithArgs("demo", ParseToolInput(`{"id":100000000000000000001}`)))

	decChecker := permissions.NewCheckerFromRules(nil, nil, []string{"demo:id=9007199254740992.25"})
	assert.Equal(t, permissions.Deny, decChecker.CheckWithArgs("demo", ParseToolInput(`{"id":9007199254740992.250}`)))
	assert.Equal(t, permissions.Ask, decChecker.CheckWithArgs("demo", ParseToolInput(`{"id":9007199254740992.0}`)))
	assert.Equal(t, permissions.Ask, decChecker.CheckWithArgs("demo", ParseToolInput(`{"id":9007199254740992.5}`)))

	// Numeric glob rules match equivalent spellings identically.
	globChecker := permissions.NewCheckerFromRules(nil, nil, []string{"demo:id=7[0-9]*"})
	for _, raw := range []string{`{"id":70}`, `{"id":70.0}`, `{"id":7e1}`, `{"id":700e-1}`} {
		assert.Equal(t, permissions.Deny, globChecker.CheckWithArgs("demo", ParseToolInput(raw)), "input=%s", raw)
	}
	assert.Equal(t, permissions.Ask, globChecker.CheckWithArgs("demo", ParseToolInput(`{"id":69}`)))

	// Numeric glob rules preserve legacy %g notation boundaries (exp < -4 or exp >= 6)
	// without rounding significant digits.
	sciGlobChecker := permissions.NewCheckerFromRules(nil, nil, []string{"demo:id=1e+*"})
	assert.Equal(t, permissions.Deny, sciGlobChecker.CheckWithArgs("demo", ParseToolInput(`{"id":1000000}`)))
	assert.Equal(t, permissions.Deny, sciGlobChecker.CheckWithArgs("demo", ParseToolInput(`{"id":1e6}`)))
	assert.Equal(t, permissions.Ask, sciGlobChecker.CheckWithArgs("demo", ParseToolInput(`{"id":100000}`)))

	fixedBoundaryChecker := permissions.NewCheckerFromRules(nil, nil, []string{"demo:id=99999*"})
	assert.Equal(t, permissions.Deny, fixedBoundaryChecker.CheckWithArgs("demo", ParseToolInput(`{"id":999999}`)))
	assert.Equal(t, permissions.Ask, fixedBoundaryChecker.CheckWithArgs("demo", ParseToolInput(`{"id":9999999}`)))

	largeGlobChecker := permissions.NewCheckerFromRules(nil, nil, []string{"demo:id=9.007199254740993e+*"})
	assert.Equal(t, permissions.Deny, largeGlobChecker.CheckWithArgs("demo", ParseToolInput(`{"id":9007199254740993}`)))
	assert.Equal(t, permissions.Ask, largeGlobChecker.CheckWithArgs("demo", ParseToolInput(`{"id":9007199254740992}`)))

	// Exponents outside int64 still compare by exact numeric value (including zero).
	zeroChecker := permissions.NewCheckerFromRules(nil, nil, []string{"demo:id=0"})
	for _, raw := range []string{`{"id":0}`, `{"id":-0.0}`, `{"id":0e9999999999999999999999999}`, `{"id":-0.0e9999999999999999999999999}`} {
		assert.Equal(t, permissions.Deny, zeroChecker.CheckWithArgs("demo", ParseToolInput(raw)), "input=%s", raw)
	}
	hugeExpChecker := permissions.NewCheckerFromRules(nil, nil, []string{"demo:id=1e9999999999999999999999999"})
	assert.Equal(t, permissions.Deny, hugeExpChecker.CheckWithArgs("demo", ParseToolInput(`{"id":10e9999999999999999999999998}`)))
	assert.Equal(t, permissions.Ask, hugeExpChecker.CheckWithArgs("demo", ParseToolInput(`{"id":10e9999999999999999999999999}`)))

	// String arguments remain exact text matches, not numeric comparisons.
	assert.Equal(t, permissions.Ask, checker.CheckWithArgs("demo", ParseToolInput(`{"id":"7.0"}`)))

	// Equivalent numeric spellings inside arrays and objects match identically,
	// while neighboring large IDs inside containers remain distinct.
	listChecker := permissions.NewCheckerFromRules(nil, nil, []string{"demo:ids=*70*"})
	for _, raw := range []string{`{"ids":[70]}`, `{"ids":[70.0]}`, `{"ids":[7e1]}`} {
		assert.Equal(t, permissions.Deny, listChecker.CheckWithArgs("demo", ParseToolInput(raw)), "input=%s", raw)
	}
	assert.Equal(t, permissions.Ask, listChecker.CheckWithArgs("demo", ParseToolInput(`{"ids":[69]}`)))

	objChecker := permissions.NewCheckerFromRules(nil, nil, []string{"demo:filter=*id:1e+06*"})
	for _, raw := range []string{`{"filter":{"id":1000000}}`, `{"filter":{"id":1e6}}`, `{"filter":{"id":1000000.0}}`} {
		assert.Equal(t, permissions.Deny, objChecker.CheckWithArgs("demo", ParseToolInput(raw)), "input=%s", raw)
	}

	nestedLargeChecker := permissions.NewCheckerFromRules(nil, nil, []string{"demo:filter=*9.007199254740993e+15*"})
	assert.Equal(t, permissions.Deny, nestedLargeChecker.CheckWithArgs("demo", ParseToolInput(`{"filter":{"ids":[9007199254740993]}}`)))
	assert.Equal(t, permissions.Ask, nestedLargeChecker.CheckWithArgs("demo", ParseToolInput(`{"filter":{"ids":[9007199254740992]}}`)))

	// Signed zero is preserved in glob formatting for nested containers without
	// changing scalar numeric equality.
	negZeroListChecker := permissions.NewCheckerFromRules(nil, nil, []string{"demo:vals=*-0*"})
	for _, raw := range []string{`{"vals":[-0]}`, `{"vals":[-0.0]}`, `{"vals":[-0e10]}`} {
		assert.Equal(t, permissions.Deny, negZeroListChecker.CheckWithArgs("demo", ParseToolInput(raw)), "input=%s", raw)
	}
	assert.Equal(t, permissions.Ask, negZeroListChecker.CheckWithArgs("demo", ParseToolInput(`{"vals":[0]}`)))

	negZeroObjChecker := permissions.NewCheckerFromRules(nil, nil, []string{"demo:filter=*offset:-0*"})
	assert.Equal(t, permissions.Deny, negZeroObjChecker.CheckWithArgs("demo", ParseToolInput(`{"filter":{"offset":-0.0}}`)))
	assert.Equal(t, permissions.Ask, negZeroObjChecker.CheckWithArgs("demo", ParseToolInput(`{"filter":{"offset":0.0}}`)))
}

func TestNewHooksInput_PreservesLargeIntegers(t *testing.T) {
	t.Parallel()
	sess := session.New()
	tc := tools.ToolCall{
		ID: "call_big",
		Function: tools.FunctionCall{
			Name:      "demo",
			Arguments: `{"id":9007199254740993,"nested":{"snowflake":1234567890123456789}}`,
		},
	}
	in := NewHooksInput(sess, tc)
	assert.Equal(t, json.Number("9007199254740993"), in.ToolInput["id"])
	nested, ok := in.ToolInput["nested"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, json.Number("1234567890123456789"), nested["snowflake"])
}

func TestNewHooksInput_PopulatesFields(t *testing.T) {
	t.Parallel()
	sess := session.New()
	tc := tools.ToolCall{
		ID: "call_42",
		Function: tools.FunctionCall{
			Name:      "read_file",
			Arguments: `{"path":"a.txt"}`,
		},
	}

	in := NewHooksInput(sess, tc)
	require.NotNil(t, in)
	assert.Equal(t, sess.ID, in.SessionID)
	assert.Equal(t, "read_file", in.ToolName)
	assert.Equal(t, "call_42", in.ToolUseID)
	assert.Equal(t, map[string]any{"path": "a.txt"}, in.ToolInput)
}

func TestNewHooksInput_InvalidArgumentsYieldsNilToolInput(t *testing.T) {
	t.Parallel()
	sess := session.New()
	tc := tools.ToolCall{
		ID: "call_43",
		Function: tools.FunctionCall{
			Name:      "noop",
			Arguments: "",
		},
	}

	in := NewHooksInput(sess, tc)
	require.NotNil(t, in)
	assert.Nil(t, in.ToolInput)
}
