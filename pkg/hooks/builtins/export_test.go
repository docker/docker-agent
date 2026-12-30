package builtins

// RegisterSnapshotForTest exposes per-test data directory isolation to
// package builtins_test without widening the public RegisterSnapshot API.
var RegisterSnapshotForTest = registerSnapshotWithDataDir
