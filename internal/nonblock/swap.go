package nonblock

// SwapRetries is how many times an open starts over when the file it opened is
// not the file it had looked at: a writer replaced it by rename in between, as
// git does for every ref update. That is four passes in all, one more than git
// gives its own reader of a loose ref (remaining_retries = 3 counts the first
// pass too, refs/files-backend.c, git 2.98).
//
// One writer renaming in a tight loop made 1362 of 200000 single-pass reads
// lose that race, never two in a row (macOS, arm64, 2026-12-30). git holds a
// lock per ref, so one writer at a time is what a ref meets. The bound is for
// a writer that is not git: it gets a refusal, not a reader that never returns.
const SwapRetries = 3
