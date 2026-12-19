.PHONY: build test vet dist clean

build:
	go build -o minimon .

test:
	go test ./...

vet:
	go vet ./...

dist:
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o dist/minimon-linux-amd64 .
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o dist/minimon-linux-arm64 .
	go build -o dist/minimon-windows-amd64.exe .

clean:
	rm -f minimon minimon.exe
