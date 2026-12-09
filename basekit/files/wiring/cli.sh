#!/usr/bin/env bash
# Sidera CLI worker bootstrap snippet.
# Set SIDERA_ACTOR only to an agent identity (never {{HUMAN_ACTOR}}).

export SIDERA_REQUIRE_CONFIG=1
export SIDERA_ACTOR="{{WORKER_ACTOR}}"

"{{SIDERA_BIN}}" --config "{{CONFIG_FILE}}" doctor
"{{SIDERA_BIN}}" --config "{{CONFIG_FILE}}" discover --sync-proposals
"{{SIDERA_BIN}}" --config "{{CONFIG_FILE}}" catalog --view index
"{{SIDERA_BIN}}" --config "{{CONFIG_FILE}}" recall --actor "{{WORKER_ACTOR}}" "example query"
