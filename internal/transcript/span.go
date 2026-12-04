package transcript

// TextSpan is a transient half-open rune range in the selected normalized view.
// FTS offsets are never persisted as source evidence or trusted as raw locators.
type TextSpan struct {
	Start int
	End   int
}
