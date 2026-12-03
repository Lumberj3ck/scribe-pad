KINDLE  ?= root@192.168.15.244
DIR     := /mnt/us/scribe-pad
SSH     := $(if $(SSHPASS),sshpass -e )ssh -o LogLevel=ERROR -o ConnectTimeout=5 $(KINDLE)
BIN     := build/scribe-padd
HOST    := build/scribe-pad

.PHONY: all daemon host test install deploy start stop restart log clean

all: daemon host

daemon: $(BIN)

host: $(HOST)

$(HOST): $(wildcard cmd/scribe-pad/*.go internal/*/*.go) go.mod
	CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o $@ ./cmd/scribe-pad

test:
	go test ./...

install: $(HOST)
	install -Dm755 $(HOST) $(HOME)/.local/bin/scribe-pad

$(BIN): $(wildcard cmd/scribe-padd/*.go) go.mod
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags='-s -w' -o $@ ./cmd/scribe-padd

# Copy via cat (dropbear may lack sftp/scp); write to .new then mv so a running binary isn't clobbered.
deploy: $(BIN)
	$(SSH) 'mkdir -p $(DIR)'
	$(SSH) 'cat > $(DIR)/scribe-padd.new && chmod +x $(DIR)/scribe-padd.new && mv $(DIR)/scribe-padd.new $(DIR)/scribe-padd' < $(BIN)
	$(SSH) 'cat > /mnt/us/documents/scribe-pad.sh' < kindle/scribe-pad.sh

start:
	$(SSH) 'pidof scribe-padd >/dev/null || (nohup $(DIR)/scribe-padd > $(DIR)/log.txt 2>&1 &) ; sleep 1; tail -n 5 $(DIR)/log.txt'

stop:
	$(SSH) 'kill $$(pidof scribe-padd) 2>/dev/null; true'

restart: stop start

log:
	$(SSH) 'tail -n 30 $(DIR)/log.txt'

clean:
	rm -rf build
