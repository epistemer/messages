module github.com/epistemer/messages/authmessages

go 1.27.4

require (
	github.com/epistemer/auth v0.3.0
	github.com/epistemer/errors v0.2.0
	github.com/epistemer/i18n v0.4.0
	github.com/epistemer/messages v0.0.0
	go.etcd.io/bbolt v1.5.0
)

require (
	github.com/epistemer/cfgx v0.3.1 // indirect
	golang.org/x/crypto v0.59.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

// remove at the v0.1.0 tag
replace github.com/epistemer/messages => ../
