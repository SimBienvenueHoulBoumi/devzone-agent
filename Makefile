.PHONY: test lint

# test : tests unitaires, puis tests avec le détecteur de course.
test:
	go test -count=1 ./...
	go test -race -count=1 ./...

# lint : formatage (gofmt -l doit être vide) et go vet.
lint:
	test -z "$$(gofmt -l .)"
	go vet ./...
