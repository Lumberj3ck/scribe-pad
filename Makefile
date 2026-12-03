KINDLE  ?= root@192.168.15.244
DIR     := /mnt/us/scribe-pad
RUN     := /var/local/scribe-pad# tablet mode: off the FUSE userstore (see kindle/hid-gadget.sh)
SSH     := $(if $(SSHPASS),sshpass -e )ssh -o LogLevel=ERROR -o ConnectTimeout=5 $(KINDLE)
BIN     := build/scribe-padd
HID     := build/scribe-hid
HOST    := build/scribe-pad
ARM     := CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags='-s -w'

.PHONY: all daemon host test install deploy start stop restart log tablet-on tablet-off tablet-log clean

all: daemon host

daemon: $(BIN) $(HID)

host: $(HOST)

$(HOST): $(wildcard cmd/scribe-pad/*.go internal/*/*.go) go.mod
	CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o $@ ./cmd/scribe-pad

test:
	go test ./...

install: $(HOST)
	install -Dm755 $(HOST) $(HOME)/.local/bin/scribe-pad

$(BIN): $(wildcard cmd/scribe-padd/*.go) go.mod
	$(ARM) -o $@ ./cmd/scribe-padd

$(HID): $(wildcard cmd/scribe-hid/*.go internal/*/*.go) go.mod
	$(ARM) -o $@ ./cmd/scribe-hid

# Copy via cat (dropbear may lack sftp/scp); write to .new then mv so a running binary isn't clobbered.
deploy: $(BIN) $(HID)
	$(SSH) 'mkdir -p $(DIR)'
	$(SSH) 'cat > $(DIR)/scribe-padd.new && chmod +x $(DIR)/scribe-padd.new && mv $(DIR)/scribe-padd.new $(DIR)/scribe-padd' < $(BIN)
	$(SSH) 'mkdir -p $(RUN)'
	$(SSH) 'cat > $(RUN)/scribe-hid.new && chmod +x $(RUN)/scribe-hid.new && mv $(RUN)/scribe-hid.new $(RUN)/scribe-hid' < $(HID)
	$(SSH) 'cat > $(RUN)/hid-gadget.sh.new && mv $(RUN)/hid-gadget.sh.new $(RUN)/hid-gadget.sh' < kindle/hid-gadget.sh
	$(SSH) 'cat > /mnt/us/documents/scribe-pad.sh' < kindle/scribe-pad.sh

start:
	$(SSH) 'pidof scribe-padd >/dev/null || (nohup $(DIR)/scribe-padd > $(DIR)/log.txt 2>&1 &) ; sleep 1; tail -n 5 $(DIR)/log.txt'

stop:
	$(SSH) 'kill $$(pidof scribe-padd) 2>/dev/null; true'

restart: stop start

log:
	$(SSH) 'tail -n 30 $(DIR)/log.txt'

# USB tablet mode. Switching drops the SSH session; the gadget script brings SSH back on the new link.
tablet-on:
	$(SSH) 'setsid sh $(RUN)/hid-gadget.sh start </dev/null >/dev/null 2>&1 &'

tablet-off:
	$(SSH) 'setsid sh $(RUN)/hid-gadget.sh down </dev/null >/dev/null 2>&1 &'

tablet-log:
	$(SSH) 'tail -n 30 $(RUN)/hid-gadget.log'

clean:
	rm -rf build
