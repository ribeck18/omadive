package stream

// ParseFastCommand is the production plain-command parser. It lives in package
// agent, which imports stream, so tests here cannot import it directly.
// terra_parser_test.go (package stream_test) assigns it in init.
//
// Test-only: this file is compiled only into the stream test binary.
var ParseFastCommand func(string) (Event, error)
