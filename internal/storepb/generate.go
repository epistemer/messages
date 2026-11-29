// Package storepb holds the protobuf records the messages outbox stores in
// bbolt.
//
// The file is messages_records.proto, not records.proto: protobuf registers
// every file by its path in one process-wide registry and panics at start
// when two packages register the same path (i18n v0.3.1 and auth hit this).
package storepb

// Regenerate with protoc 3.21.x and the protoc-gen-go version pinned in
// go.mod. See docs/adr/0006-protobuf-records.md.
//go:generate sh -c "protoc --plugin=protoc-gen-go=\"$(go tool -n protoc-gen-go)\" --go_out=. --go_opt=paths=source_relative messages_records.proto"
