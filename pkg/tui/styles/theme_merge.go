package styles

import "cmp"

// mergeTheme merges override onto base, returning a new theme.
// Only non-empty fields in override replace base values.
func mergeTheme(base, override *Theme) *Theme {
	return &Theme{
		Version:  cmp.Or(override.Version, base.Version),
		Name:     cmp.Or(override.Name, base.Name),
		Ref:      base.Ref,
		Colors:   mergeColors(base.Colors, override.Colors),
		Chroma:   mergeChromaColors(base.Chroma, override.Chroma),
		Markdown: mergeMarkdownTheme(base.Markdown, override.Markdown),
	}
}

func mergeColors(base, override ThemeColors) ThemeColors {
	editorBg := base.EditorBg
	switch {
	case override.EditorBg != "":
		editorBg = override.EditorBg
	case override.Background != "":
		editorBg = RGBToHex(ColorToRGB(raisedEditorColor(override)))
	case override.TabBg != "":
		editorBg = override.TabBg
	}

	agentHues := base.AgentHues
	if len(override.AgentHues) > 0 {
		agentHues = override.AgentHues
	}

	return ThemeColors{
		// Text colors
		TextBright:    cmp.Or(override.TextBright, base.TextBright),
		TextPrimary:   cmp.Or(override.TextPrimary, base.TextPrimary),
		TextSecondary: cmp.Or(override.TextSecondary, base.TextSecondary),
		TextMuted:     cmp.Or(override.TextMuted, base.TextMuted),
		TextFaint:     cmp.Or(override.TextFaint, base.TextFaint),
		// Accent colors
		Accent:      cmp.Or(override.Accent, base.Accent),
		AccentMuted: cmp.Or(override.AccentMuted, base.AccentMuted),
		// Background colors
		Background:    cmp.Or(override.Background, base.Background),
		BackgroundAlt: cmp.Or(override.BackgroundAlt, base.BackgroundAlt),
		// Border colors
		BorderSecondary: cmp.Or(override.BorderSecondary, base.BorderSecondary),
		// Status colors
		Success:   cmp.Or(override.Success, base.Success),
		Error:     cmp.Or(override.Error, base.Error),
		Warning:   cmp.Or(override.Warning, base.Warning),
		Info:      cmp.Or(override.Info, base.Info),
		Highlight: cmp.Or(override.Highlight, base.Highlight),
		// Brand colors
		Brand:   cmp.Or(override.Brand, base.Brand),
		BrandBg: cmp.Or(override.BrandBg, base.BrandBg),
		// Error colors
		ErrorStrong: cmp.Or(override.ErrorStrong, base.ErrorStrong),
		ErrorDark:   cmp.Or(override.ErrorDark, base.ErrorDark),
		// Spinner colors
		SpinnerDim:       cmp.Or(override.SpinnerDim, base.SpinnerDim),
		SpinnerBright:    cmp.Or(override.SpinnerBright, base.SpinnerBright),
		SpinnerBrightest: cmp.Or(override.SpinnerBrightest, base.SpinnerBrightest),
		// Diff colors
		DiffAddBg:    cmp.Or(override.DiffAddBg, base.DiffAddBg),
		DiffRemoveBg: cmp.Or(override.DiffRemoveBg, base.DiffRemoveBg),
		// UI element colors
		LineNumber:      cmp.Or(override.LineNumber, base.LineNumber),
		Separator:       cmp.Or(override.Separator, base.Separator),
		Selected:        cmp.Or(override.Selected, base.Selected),
		SelectedFg:      cmp.Or(override.SelectedFg, base.SelectedFg),
		SuggestionGhost: cmp.Or(override.SuggestionGhost, base.SuggestionGhost),
		EditorBg:        editorBg,
		TabBg:           cmp.Or(override.TabBg, base.TabBg),
		TabActiveBg:     cmp.Or(override.TabActiveBg, base.TabActiveBg),
		TabActiveFg:     cmp.Or(override.TabActiveFg, base.TabActiveFg),
		TabInactiveFg:   cmp.Or(override.TabInactiveFg, base.TabInactiveFg),
		TabBorder:       cmp.Or(override.TabBorder, base.TabBorder),
		Placeholder:     cmp.Or(override.Placeholder, base.Placeholder),
		// Badge colors
		BadgeAccent:  cmp.Or(override.BadgeAccent, base.BadgeAccent),
		BadgeInfo:    cmp.Or(override.BadgeInfo, base.BadgeInfo),
		BadgeSuccess: cmp.Or(override.BadgeSuccess, base.BadgeSuccess),
		// Agent colors
		AgentHues: agentHues,
	}
}

func mergeChromaColors(base, override ChromaColors) ChromaColors {
	return ChromaColors{
		ErrorFg:             cmp.Or(override.ErrorFg, base.ErrorFg),
		ErrorBg:             cmp.Or(override.ErrorBg, base.ErrorBg),
		Success:             cmp.Or(override.Success, base.Success),
		Comment:             cmp.Or(override.Comment, base.Comment),
		CommentPreproc:      cmp.Or(override.CommentPreproc, base.CommentPreproc),
		Keyword:             cmp.Or(override.Keyword, base.Keyword),
		KeywordReserved:     cmp.Or(override.KeywordReserved, base.KeywordReserved),
		KeywordNamespace:    cmp.Or(override.KeywordNamespace, base.KeywordNamespace),
		KeywordType:         cmp.Or(override.KeywordType, base.KeywordType),
		Operator:            cmp.Or(override.Operator, base.Operator),
		Punctuation:         cmp.Or(override.Punctuation, base.Punctuation),
		NameBuiltin:         cmp.Or(override.NameBuiltin, base.NameBuiltin),
		NameTag:             cmp.Or(override.NameTag, base.NameTag),
		NameAttribute:       cmp.Or(override.NameAttribute, base.NameAttribute),
		NameDecorator:       cmp.Or(override.NameDecorator, base.NameDecorator),
		LiteralNumber:       cmp.Or(override.LiteralNumber, base.LiteralNumber),
		LiteralString:       cmp.Or(override.LiteralString, base.LiteralString),
		LiteralStringEscape: cmp.Or(override.LiteralStringEscape, base.LiteralStringEscape),
		GenericDeleted:      cmp.Or(override.GenericDeleted, base.GenericDeleted),
		GenericSubheading:   cmp.Or(override.GenericSubheading, base.GenericSubheading),
		Background:          cmp.Or(override.Background, base.Background),
	}
}

func mergeMarkdownTheme(base, override MarkdownTheme) MarkdownTheme {
	return MarkdownTheme{
		Heading:    cmp.Or(override.Heading, base.Heading),
		Link:       cmp.Or(override.Link, base.Link),
		Strong:     cmp.Or(override.Strong, base.Strong),
		Code:       cmp.Or(override.Code, base.Code),
		CodeBg:     cmp.Or(override.CodeBg, base.CodeBg),
		Blockquote: cmp.Or(override.Blockquote, base.Blockquote),
		List:       cmp.Or(override.List, base.List),
		HR:         cmp.Or(override.HR, base.HR),
	}
}
