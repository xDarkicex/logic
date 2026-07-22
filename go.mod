module github.com/xDarkicex/logic

go 1.25.7

require (
	github.com/xDarkicex/gobdd v0.1.5
	github.com/xDarkicex/memory v1.2.7
)

require golang.org/x/sys v0.43.0 // indirect

replace (
	github.com/xDarkicex/gobdd => ../gobdd
	github.com/xDarkicex/memory => ../memory
)
