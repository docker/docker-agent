package providerutil

import "context"

type budgetWarningKey struct{}

// WithBudgetWarning marks this model turn as nearing its configured budget.
func WithBudgetWarning(ctx context.Context) context.Context {
	return context.WithValue(ctx, budgetWarningKey{}, true)
}

// BudgetWarning reports whether this model turn has reached a warning threshold.
func BudgetWarning(ctx context.Context) bool {
	value, _ := ctx.Value(budgetWarningKey{}).(bool)
	return value
}
