package storepb_test

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	_ "github.com/epistemer/messages/internal/storepb"
)

// protobuf-go registers every .proto file by its path in one registry per
// process, and panics at start when two packages register the same path. A
// bare "records.proto" collided between i18n and auth, so messages' path
// carries its own name, as theirs now do.
func TestRegisteredPathIsUnique(t *testing.T) {
	for _, name := range []protoreflect.FullName{
		"messages.store.v1.Record",
		"messages.store.v1.Body",
	} {
		d, err := protoregistry.GlobalFiles.FindDescriptorByName(name)
		if err != nil {
			t.Fatalf("%s is not registered: %v", name, err)
		}
		path := d.ParentFile().Path()
		if path == "records.proto" || !strings.Contains(path, "messages") {
			t.Fatalf("%s is registered in %q, want a path that names messages", name, path)
		}
	}
}
