package safety

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPolicyNormalize(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   Policy
		want Policy
	}{
		{"", ""},
		{PolicyStrict, PolicyStrict},
		{PolicyBalanced, PolicyBalanced},
		{PolicyRestricted, PolicyRestricted},
		{PolicyAutonomous, PolicyAutonomous},
		{"unsafe", PolicyAutonomous},
		{"safer", PolicyBalanced},
		{"safe-auto", PolicyBalanced},
		{"unknown-mode", PolicyStrict},
	}

	for _, tc := range cases {
		assert.Equal(t, tc.want, tc.in.Normalize(), "Normalize(%q)", tc.in)
	}
}

func TestPolicyIsValid(t *testing.T) {
	t.Parallel()

	for _, valid := range []Policy{"", PolicyStrict, PolicyBalanced, PolicyRestricted, PolicyAutonomous, "unsafe", "safer", "safe-auto"} {
		assert.True(t, valid.IsValid(), "IsValid(%q)", valid)
	}
	assert.False(t, Policy("bogus").IsValid())
}

func TestMinPolicy(t *testing.T) {
	t.Parallel()

	assert.Equal(t, Policy(""), MinPolicy("", PolicyBalanced))
	assert.Equal(t, Policy(""), MinPolicy(PolicyBalanced, ""))
	assert.Equal(t, PolicyStrict, MinPolicy(PolicyStrict, PolicyAutonomous))
	assert.Equal(t, PolicyBalanced, MinPolicy(PolicyRestricted, PolicyBalanced))
	assert.Equal(t, PolicyRestricted, MinPolicy(PolicyAutonomous, PolicyRestricted))
	assert.Equal(t, PolicyBalanced, MinPolicy("safer", "unsafe"))
}

func TestModeStateTransitions(t *testing.T) {
	t.Parallel()

	var st ModeState
	assert.Equal(t, Policy(""), st.Effective())

	st.SetToolsApproved(true)
	assert.Equal(t, PolicyAutonomous, st.Effective())
	assert.True(t, st.ToolsApproved)

	st.SetPolicy(PolicyBalanced)
	assert.Equal(t, PolicyBalanced, st.Effective())
	assert.False(t, st.ToolsApproved)
	assert.Empty(t, st.Prior)

	st.ToggleYolo()
	assert.Equal(t, PolicyAutonomous, st.Effective())
	assert.Equal(t, PolicyBalanced, st.Prior)
	assert.True(t, st.ToolsApproved)

	st.ToggleYolo()
	assert.Equal(t, PolicyBalanced, st.Effective())
	assert.Empty(t, st.Prior)
	assert.False(t, st.ToolsApproved)

	st.Restore("unsafe", "safer")
	assert.Equal(t, PolicyAutonomous, st.Policy)
	assert.Equal(t, PolicyBalanced, st.Prior)
	assert.True(t, st.ToolsApproved)
}
