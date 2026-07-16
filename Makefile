.PHONY: test-checkptr

test-checkptr:
	go test -tags=checkptr_full -gcflags=all=-d=checkptr=2 ./... -count=1
