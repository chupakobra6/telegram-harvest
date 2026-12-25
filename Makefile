CLI := bin/telegram-harvest
BINDIR ?= $(HOME)/.local/bin
GO_FILES = $(shell find cmd internal -type f -name '*.go' | sort)
GO_BUILD_FLAGS := -trimpath
PROFILE ?=
PROFILE_ARG = --profile "$(PROFILE)"
REQUIRE_PROFILE = @test -n "$(strip $(PROFILE))" || { printf "PROFILE=main|study|<account-name> is required\n"; exit 2; }
MEDIA_LIMIT_FLAGS = \
	$(if $(strip $(MAX_PHOTO_BYTES)),--max-photo-bytes "$(MAX_PHOTO_BYTES)",) \
	$(if $(strip $(MAX_DOCUMENT_BYTES)),--max-document-bytes "$(MAX_DOCUMENT_BYTES)",) \
	$(if $(strip $(MAX_AUDIO_BYTES)),--max-audio-bytes "$(MAX_AUDIO_BYTES)",) \
	$(if $(strip $(MAX_VIDEO_BYTES)),--max-video-bytes "$(MAX_VIDEO_BYTES)",)
TRANSCRIPTION_FLAGS = \
	$(if $(strip $(TRANSCRIBE)),--transcribe="$(TRANSCRIBE)",) \
	$(if $(strip $(RETAIN_TRANSCRIPTION_MEDIA)),--retain-transcription-media="$(RETAIN_TRANSCRIPTION_MEDIA)",) \
	$(if $(strip $(TRANSCRIBE_VIDEO)),--transcribe-video="$(TRANSCRIBE_VIDEO)",) \
	$(if $(strip $(TRANSCRIPT_DIR)),--transcript-dir "$(TRANSCRIPT_DIR)",)

.DEFAULT_GOAL := help

.PHONY: message-prepare message-show message-send message-draft

.PHONY: help setup build check-build-inputs install fmt fmt-check test race check check-enums audit verify account-add account-list doctor login daily daily-catchup daily-download-media transcribe-file chats topics dump sync account-sync account-folders account-organize interview-topic-update interview-topic-publish print-shop-publish direct-reply interview-topic-replace-video download-media compact agent-view refresh-agent-view clean

help:
	@printf "Available commands:\\n"
	@printf "  make setup   # download pinned Go dependencies\\n"
	@printf "  make build   # build the reusable local CLI binary\\n"
	@printf "  make install # link the built CLI in BINDIR (default: ~/.local/bin)\\n"
	@printf "  make fmt     # gofmt project files\\n"
	@printf "  make test    # go test ./...\\n"
	@printf "  make race    # run tests with the race detector\\n"
	@printf "  make check   # formatting, modules, enum switches, vet, and tests\\n"
	@printf "  make audit   # static analysis and reachable vulnerability scan\\n"
	@printf "  make verify  # full local validation\\n"
	@printf "  make account-add ACCOUNT_NAME=work API_PROFILE=main # register a full-account profile\\n"
	@printf "  make account-list # list registered full-account profiles\\n"
	@printf "  make doctor PROFILE=main|study|<account-name> # show config/session status\\n"
	@printf "  make login PROFILE=main|study|<account-name>  # authorize by phone, Telegram code, and optional 2FA\\n"
	@printf "  make daily PROFILE=main DATE=today|yesterday|YYYY-MM-DD # build one daily report\\n"
	@printf "  make daily-catchup PROFILE=main # generate missing days and one merged handoff file\\n"
	@printf "  make daily-catchup PROFILE=main RECAP=1 [FROM=RFC3339] [TO=RFC3339] # personal recap sources through request time\\n"
	@printf "  make daily-download-media PROFILE=main # manual uncapped daily media fetch; CHAT=... MESSAGE_ID=...\\n"
	@printf "  make transcribe-file PROFILE=main INPUT=... OUTPUT=... [ASR_LANGUAGE=auto|ru|en] [REQUIRE_FULL_SPEECH_COVERAGE=1|REPORT_FULL_SPEECH_COVERAGE=1] # local ASR\\n"
	@printf "  make chats PROFILE=study # list dialogs; ALL=1 includes ordinary + archived; QUERY='вшэ' filters\\n"
	@printf "  make topics PROFILE=study # list topics for CHAT=<allowed forum id>\\n"
	@printf "  make dump PROFILE=study # dump allowed study chat; CHAT=<listed-id-or-username> OUT=...\\n"
	@printf "  make sync PROFILE=study # exhaustive incremental; REFRESH_FROM=YYYY-MM-DD rechecks edits\\n"
	@printf "  make sync PROFILE=main DOWNLOAD_MEDIA=1 TRANSCRIBE=1 [RETAIN_TRANSCRIPTION_MEDIA=1] [TRANSCRIBE_VIDEO=...] [TRANSCRIPT_DIR=...]\\n"
	@printf "  make account-sync PROFILE=<account-name> # full account history after login; REFRESH_FROM=YYYY-MM-DD rechecks edits\\n"
	@printf "  bin/telegram-harvest --profile main arina-description-picture --png FILE [--apply PREVIEW_SHA256] # BotFather, photo only\\n"
	@printf "  bin/telegram-harvest --profile main arina-webview -- /absolute/consumer [args...] # direct local stdin handoff\\n"
	@printf "  make account-folders PROFILE=<account-name> # read sanitized folder filters\\n"
	@printf "  make account-organize PROFILE=<account-name> MANIFEST=/private/review.json [APPLY=1] # dry-run; Отработка + archive or restore\\n"
	@printf "  make interview-topic-update PROFILE=main MANIFEST=/private/review.json [APPLY=1] # own edits and two backed-up ZIP removals in fixed topic\\n"
	@printf "  make direct-reply PROFILE=main MANIFEST=/absolute/private.json [APPLY=1] [DETAILS=1] # dry-run; authorized text, XLSX or ZIP reply\\n"
	@printf "  make message-prepare PROFILE=main TO=@username MANIFEST=/absolute/private.json [TEXT_FILE=...] [FILE=...] [TOPIC=ID] [REPLY_TO=ID] [DRAFT=1 | INTENT=KEY] [SHOW=1]\\n"
	@printf "  make message-show PROFILE=main MANIFEST=/absolute/private.json # exact offline review\\n"
	@printf "  make message-send PROFILE=main MANIFEST=/absolute/private.json [APPLY=1] # dry-run unless explicitly authorized\\n"
	@printf "  make message-draft PROFILE=main MANIFEST=/absolute/private.json [APPLY=1] # dry-run; apply saves a native text draft\\n"
	@printf "  make print-shop-publish PROFILE=main MANIFEST=/private/review.json [APPLY=1] [DETAILS=1] # dry-run; text/PDF/MP4 in fixed print-shop group\\n"
	@printf "  make interview-topic-publish PROFILE=main MANIFEST=/private/review.json [APPLY=1] # dry-run; new posts in fixed interview topic\\n"
	@printf "  make interview-topic-replace-video PROFILE=main MANIFEST=/private/review.json [APPLY=1] # dry-run; replace audio 2362/2365 with video\\n"
	@printf "  make download-media PROFILE=study # manual uncapped media fetch; CHAT=... MESSAGE_ID=...\\n"
	@printf "  bin/telegram-harvest --profile study search [--index] [--full] [--context] [--revisions] [--since DATE] FILE.jsonl ... # phrase on stdin\n"
	@printf "  make compact PROFILE=study # low-level: compact an existing JSONL for agents\\n"
	@printf "  make agent-view PROFILE=study # low-level: build Markdown navigation from JSONL\\n"
	@printf "  make refresh-agent-view PROFILE=study # update Markdown navigation and messages.toon\\n"
	@printf "  make clean   # remove build artifacts; keep harvested data and runtime state\\n"

setup:
	go mod download

build: $(CLI)

install: $(CLI)
	@mkdir -p "$(BINDIR)"
	@target="$(abspath $(CLI))"; \
	if [ "$$(readlink "$(BINDIR)/telegram-harvest")" != "$$target" ]; then \
		ln -s "$$target" "$(BINDIR)/"; \
	fi

check-build-inputs:

$(CLI): check-build-inputs
	@set -eu; \
	fingerprint() { \
		toolchain=$$(go env -json GOVERSION GOOS GOARCH CGO_ENABLED GOFLAGS) || return; \
		files=$$(find cmd internal -type f -name '*.go' -exec shasum -a 256 {} +) || return; \
		files=$$(printf '%s\n' "$$files" | LC_ALL=C sort) || return; \
		modules=$$(shasum -a 256 go.mod go.sum) || return; \
		digest=$$(printf '%s\n' "$(GO_BUILD_FLAGS)" "$$toolchain" "$$files" "$$modules" | shasum -a 256) || return; \
		printf '%s\n' "$${digest%% *}"; \
	}; \
	key=$$(fingerprint); \
	stamp="$(dir $@).go-sources-$$key"; \
	if [ "$@" -ef "$$stamp" ]; then exit 0; fi; \
	mkdir -p "$(dir $@)"; \
	stage=$$(mktemp -d "$(dir $@).build.XXXXXXXX"); \
	trap 'rm -rf "$$stage"' 0; \
	trap 'exit 1' HUP INT TERM; \
	go build $(GO_BUILD_FLAGS) -o "$$stage/binary" ./cmd/telegram-harvest; \
	if [ "$$key" != "$$(fingerprint)" ]; then \
		printf '%s\n' 'Сборочные входы изменились во время сборки. Повтори make build.' >&2; exit 1; \
	fi; \
	ln "$$stage/binary" "$$stage/stamp"; \
	mv -f "$$stage/binary" "$@"; \
	mv -f "$$stage/stamp" "$$stamp"; \
	for old in "$(dir $@)".go-sources-*; do \
		if [ "$$old" != "$$stamp" ]; then rm -f "$$old"; fi; \
	done

fmt:
	gofmt -w $(GO_FILES)

fmt-check:
	@unformatted="$$(gofmt -l $(GO_FILES))" || exit $$?; test -z "$$unformatted" || { printf "Unformatted Go files:\\n%s\\n" "$$unformatted"; exit 1; }

test:
	go test ./...

race:
	go test -race ./...

check: fmt-check check-enums
	go mod tidy -diff
	go mod verify
	go vet ./...
	go test ./...

check-enums:
	go run github.com/nishanths/exhaustive/cmd/exhaustive@v0.18.0 ./...

audit: check-enums
	go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
	go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...

verify: check race audit

doctor login daily daily-catchup daily-download-media transcribe-file chats topics dump sync account-sync account-folders account-organize interview-topic-update interview-topic-publish print-shop-publish direct-reply interview-topic-replace-video download-media compact agent-view: $(CLI)

account-add account-list: $(CLI)

account-add:
	@test -n "$(strip $(ACCOUNT_NAME))" || { printf "ACCOUNT_NAME is required\\n"; exit 2; }
	@test -n "$(strip $(API_PROFILE))" || { printf "API_PROFILE=main|study is required\\n"; exit 2; }
	$(CLI) account add --name "$(ACCOUNT_NAME)" --api-profile "$(API_PROFILE)"

account-list:
	$(CLI) account list

doctor:
	$(REQUIRE_PROFILE)
	$(CLI) $(PROFILE_ARG) doctor

login:
	$(REQUIRE_PROFILE)
	$(CLI) $(PROFILE_ARG) login

daily:
	$(REQUIRE_PROFILE)
	$(CLI) $(PROFILE_ARG) daily --date "$(or $(DATE),today)" $(if $(strip $(OUT)),--out "$(OUT)",) $(if $(strip $(MARKDOWN_OUT)),--markdown-out "$(MARKDOWN_OUT)",) $(if $(strip $(DIALOG_LIMIT)),--dialog-limit "$(DIALOG_LIMIT)",) $(if $(strip $(DOWNLOAD_MEDIA)),--download-media="$(DOWNLOAD_MEDIA)",) $(if $(strip $(MEDIA_DIR)),--media-dir "$(MEDIA_DIR)",) $(MEDIA_LIMIT_FLAGS) $(if $(strip $(TRANSCRIBE)),--transcribe="$(TRANSCRIBE)",) $(if $(strip $(TRANSCRIBE_VIDEO)),--transcribe-video="$(TRANSCRIBE_VIDEO)",) $(if $(strip $(PROGRESS)),--progress,)

daily-catchup:
	$(REQUIRE_PROFILE)
	$(CLI) $(PROFILE_ARG) daily-catchup $(if $(strip $(RECAP)),--recap,) $(if $(strip $(FROM)),--from "$(FROM)",) $(if $(strip $(TO)),--to "$(TO)",) $(if $(strip $(CONFIRM_RECAP)),--confirm-recap "$(CONFIRM_RECAP)",) $(if $(strip $(DELIVERY_REF)),--delivery-ref "$(DELIVERY_REF)",) $(if $(strip $(REPORT_DIR)),--report-dir "$(REPORT_DIR)",) $(if $(strip $(DIALOG_LIMIT)),--dialog-limit "$(DIALOG_LIMIT)",) $(if $(strip $(DOWNLOAD_MEDIA)),--download-media="$(DOWNLOAD_MEDIA)",) $(if $(strip $(MEDIA_DIR)),--media-dir "$(MEDIA_DIR)",) $(MEDIA_LIMIT_FLAGS) $(if $(strip $(TRANSCRIBE)),--transcribe="$(TRANSCRIBE)",) $(if $(strip $(TRANSCRIBE_VIDEO)),--transcribe-video="$(TRANSCRIBE_VIDEO)",) $(if $(strip $(PROGRESS)),--progress,)

daily-download-media:
	$(REQUIRE_PROFILE)
	$(CLI) $(PROFILE_ARG) daily-download-media --chat "$(CHAT)" --message-id "$(MESSAGE_ID)" $(if $(strip $(INDEX)),--index "$(INDEX)",) $(if $(strip $(OUT_DIR)),--out-dir "$(OUT_DIR)",) $(if $(strip $(OVERWRITE)),--overwrite,) $(if $(strip $(JSON)),--json,)

transcribe-file:
	$(REQUIRE_PROFILE)
	@test -n "$(strip $(INPUT))" || { printf "INPUT is required\\n"; exit 2; }
	@test -n "$(strip $(OUTPUT))" || { printf "OUTPUT is required\\n"; exit 2; }
	$(CLI) $(PROFILE_ARG) transcribe-file --input "$(INPUT)" --output "$(OUTPUT)" $(if $(strip $(ASR_LANGUAGE)),--language "$(ASR_LANGUAGE)",) $(if $(filter 1,$(REQUIRE_FULL_SPEECH_COVERAGE)),--require-full-speech-coverage,) $(if $(filter 1,$(REPORT_FULL_SPEECH_COVERAGE)),--report-full-speech-coverage,)

chats:
	$(REQUIRE_PROFILE)
	$(CLI) $(PROFILE_ARG) chats $(if $(strip $(ALL)),--all,) $(if $(strip $(QUERY)),--query "$(QUERY)",)

topics:
	$(REQUIRE_PROFILE)
	$(CLI) $(PROFILE_ARG) topics --chat "$(CHAT)"

dump:
	$(REQUIRE_PROFILE)
	$(CLI) $(PROFILE_ARG) dump --chat "$(CHAT)" --out "$(or $(OUT),chat.jsonl)" $(if $(strip $(FROM)),--from "$(FROM)",) $(if $(strip $(TO)),--to "$(TO)",) $(if $(strip $(ALL)),--all,) $(if $(strip $(LIMIT)),--limit "$(LIMIT)",) $(if $(strip $(DOWNLOAD_MEDIA)),--download-media="$(DOWNLOAD_MEDIA)",) $(if $(strip $(MEDIA_DIR)),--media-dir "$(MEDIA_DIR)",) $(if $(strip $(MEDIA_SENDER_ID)),--media-sender-id "$(MEDIA_SENDER_ID)",) $(MEDIA_LIMIT_FLAGS) $(TRANSCRIPTION_FLAGS) $(if $(strip $(ASR_LOG)),--asr-log "$(ASR_LOG)",)

sync:
	$(REQUIRE_PROFILE)
	$(CLI) $(PROFILE_ARG) sync --chat "$(CHAT)" --name "$(NAME)" $(if $(strip $(ALL)),--all,) $(if $(strip $(RESET)),--reset,) $(if $(strip $(RESET_MERGED)),--reset-merged,) $(if $(strip $(REFRESH_FROM)),--refresh-from "$(REFRESH_FROM)",) $(if $(strip $(MERGED_OUT)),--merged-out "$(MERGED_OUT)",) $(if $(strip $(DOWNLOAD_MEDIA)),--download-media="$(DOWNLOAD_MEDIA)",) $(if $(strip $(MEDIA_DIR)),--media-dir "$(MEDIA_DIR)",) $(MEDIA_LIMIT_FLAGS) $(TRANSCRIPTION_FLAGS)

account-sync:
	$(REQUIRE_PROFILE)
	$(CLI) $(PROFILE_ARG) account-sync $(if $(strip $(REFRESH_FROM)),--refresh-from "$(REFRESH_FROM)",) $(if $(strip $(PROGRESS)),--progress,)

account-folders:
	$(REQUIRE_PROFILE)
	$(CLI) $(PROFILE_ARG) account-folders

account-organize:
	$(REQUIRE_PROFILE)
	@test -n "$(strip $(MANIFEST))" || { printf "MANIFEST is required\n"; exit 2; }
	$(CLI) $(PROFILE_ARG) account-organize --manifest "$(MANIFEST)" $(if $(filter 1,$(APPLY)),--apply,)

interview-topic-update:
	$(REQUIRE_PROFILE)
	@test -n "$(strip $(MANIFEST))" || { printf "MANIFEST is required\n"; exit 2; }
	$(CLI) $(PROFILE_ARG) interview-topic-update --manifest "$(MANIFEST)" $(if $(filter 1,$(APPLY)),--apply,)

interview-topic-publish:
	$(REQUIRE_PROFILE)
	@test -n "$(strip $(MANIFEST))" || { printf "MANIFEST is required\n"; exit 2; }
	$(CLI) $(PROFILE_ARG) interview-topic-publish --manifest "$(MANIFEST)" $(if $(filter 1,$(APPLY)),--apply,)

direct-reply:
	$(REQUIRE_PROFILE)
	@test -n "$(strip $(MANIFEST))" || { printf "MANIFEST is required\n"; exit 2; }
	$(CLI) $(PROFILE_ARG) direct-reply --manifest "$(MANIFEST)" $(if $(filter 1,$(APPLY)),--apply,) $(if $(filter 1,$(DETAILS)),--details,)

# Quote message paths and identifiers as shell literals, including embedded apostrophes.
message-arg = '$(subst ','"'"',$(1))'

message-prepare message-show message-send message-draft: $(CLI)

message-prepare:
	@$(CLI) --profile $(call message-arg,$(value PROFILE)) message prepare --to $(call message-arg,$(value TO)) --manifest $(call message-arg,$(value MANIFEST)) $(if $(value TEXT_FILE),--text-file $(call message-arg,$(value TEXT_FILE))) $(if $(value FILE),--file $(call message-arg,$(value FILE))) $(if $(value TOPIC),--topic $(call message-arg,$(value TOPIC))) $(if $(value REPLY_TO),--reply-to $(call message-arg,$(value REPLY_TO))) $(if $(filter 1,$(DRAFT)),--draft) $(if $(value INTENT),--intent $(call message-arg,$(value INTENT))) $(if $(filter 1,$(SHOW)),--show)

message-show:
	@$(CLI) --profile $(call message-arg,$(value PROFILE)) message show --manifest $(call message-arg,$(value MANIFEST))

message-send message-draft:
	@$(CLI) --profile $(call message-arg,$(value PROFILE)) message $(@:message-%=%) --manifest $(call message-arg,$(value MANIFEST)) $(if $(filter 1,$(APPLY)),--apply)

print-shop-publish:
	$(REQUIRE_PROFILE)
	@test -n "$(strip $(MANIFEST))" || { printf "MANIFEST is required\n"; exit 2; }
	$(CLI) $(PROFILE_ARG) print-shop-publish --manifest "$(MANIFEST)" $(if $(filter 1,$(APPLY)),--apply,) $(if $(filter 1,$(DETAILS)),--details,)

interview-topic-replace-video:
	$(REQUIRE_PROFILE)
	@test -n "$(strip $(MANIFEST))" || { printf "MANIFEST is required\n"; exit 2; }
	$(CLI) $(PROFILE_ARG) interview-topic-replace-video --manifest "$(MANIFEST)" $(if $(filter 1,$(APPLY)),--apply,)

download-media:
	$(REQUIRE_PROFILE)
	$(CLI) $(PROFILE_ARG) download-media --chat "$(CHAT)" --message-id "$(MESSAGE_ID)" $(if $(strip $(INDEX)),--index "$(INDEX)",) $(if $(strip $(OUT_DIR)),--out-dir "$(OUT_DIR)",) $(if $(strip $(OVERWRITE)),--overwrite,) $(if $(strip $(JSON)),--json,)

compact:
	$(REQUIRE_PROFILE)
	$(CLI) $(PROFILE_ARG) compact --in "$(or $(IN),messages.jsonl)" --out "$(or $(OUT),messages.toon)" $(if $(strip $(SINCE)),--since "$(SINCE)",) $(if $(strip $(LIMIT)),--limit "$(LIMIT)",) $(if $(strip $(INCLUDE_SERVICE)),--include-service,)

agent-view:
	$(REQUIRE_PROFILE)
	$(CLI) $(PROFILE_ARG) agent-view --in "$(or $(IN),messages.jsonl)" --out-dir "$(or $(OUT_DIR),agent-view)" $(if $(strip $(SINCE)),--since "$(SINCE)",) $(if $(strip $(RECENT)),--recent "$(RECENT)",) $(if $(strip $(INCLUDE_SERVICE)),--include-service,) $(if $(strip $(REBUILD)),--rebuild,)

refresh-agent-view: agent-view compact

clean:
	rm -rf artifacts telegram-harvest bin
