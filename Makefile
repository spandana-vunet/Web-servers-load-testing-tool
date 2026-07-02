.PHONY: build test clean report

BIN := bin

build:
	@mkdir -p $(BIN)
	go build -o $(BIN)/loadgen ./cmd/loadgen
	go build -o $(BIN)/monitor ./cmd/monitor
	go build -o $(BIN)/report  ./cmd/report
	go build -o $(BIN)/run     ./cmd/run
	@echo "built -> $(BIN)/{loadgen,monitor,report,run}"

test:
	go test ./...

# Generate the HTML report from whatever results/ folders exist.
report: build
	./$(BIN)/report

clean:
	rm -rf $(BIN) results reports
