module github.com/epistemer/messages

go 1.27.4

require (
	github.com/epistemer/cfgx v0.3.1
	github.com/epistemer/errors v0.2.0
	github.com/epistemer/i18n v0.4.0
	go.etcd.io/bbolt v1.5.0
	google.golang.org/protobuf v1.36.12
)

require golang.org/x/sys v0.49.0 // indirect

tool google.golang.org/protobuf/cmd/protoc-gen-go
