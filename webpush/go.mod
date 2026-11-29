module github.com/epistemer/messages/webpush

go 1.27.4

require (
	github.com/epistemer/cfgx v0.3.1
	github.com/epistemer/messages v0.0.0
)

require (
	github.com/epistemer/errors v0.2.0 // indirect
	github.com/epistemer/i18n v0.4.0 // indirect
	go.etcd.io/bbolt v1.5.0 // indirect
	golang.org/x/sys v0.49.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

// Remove this replace directive when github.com/epistemer/messages v0.1.0 is tagged.
replace github.com/epistemer/messages => ../
