module github.com/epistemer/messages/messagesschema

go 1.27.4

tool github.com/epistemer/cfgx/cmd/cfgx

require (
	github.com/epistemer/cfgx v0.3.1
	github.com/epistemer/messages v0.0.0
	github.com/epistemer/messages/webpush v0.0.0-00010101000000-000000000000
	github.com/spf13/cobra v1.10.2
)

require (
	github.com/epistemer/errors v0.2.0 // indirect
	github.com/epistemer/i18n v0.4.0 // indirect
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/spf13/pflag v1.0.10 // indirect
	go.etcd.io/bbolt v1.5.0 // indirect
	go.yaml.in/yaml/v4 v4.0.0 // indirect
	golang.org/x/mod v0.42.0 // indirect
	golang.org/x/sync v0.24.0 // indirect
	golang.org/x/sys v0.49.0 // indirect
	golang.org/x/tools v0.52.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

// remove at the v0.1.0 tag
replace github.com/epistemer/messages => ../

// remove at the v0.1.0 tag
replace github.com/epistemer/messages/webpush => ../webpush
