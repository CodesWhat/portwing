#!/bin/bash -eu
# SPDX-License-Identifier: MIT
# ClusterFuzzLite build script for Portwing.
#
# Runs inside the image defined by .clusterfuzzlite/Dockerfile. base-builder
# has already exported $SRC, $OUT, $WORK, $CC/$CXX, $CFLAGS/$CXXFLAGS,
# $LIB_FUZZING_ENGINE and $SANITIZER; do not set them here.
#
# Every target below is one of the fifty-nine Go native `func Fuzz*(f *testing.F)`
# functions the other tiers already run. The fuzz bodies are the same code in
# every tier; see "what a target may depend on" below for the two placement
# rules this tier adds:
#
#   tier 0  lefthook pre-push      5s per fuzzer
#   tier 1  ci-verify.yml          60s per fuzzer, every push/PR
#   tier 2  quality-fuzz-nightly   5m per fuzzer, daily
#   tier 3  quality-fuzz-monthly   1h per fuzzer, monthly
#   tier 4  ClusterFuzzLite        this file — libFuzzer + AddressSanitizer,
#                                  corpus committed to a branch, not cached
#
# What a target may depend on
# ---------------------------
# `compile_native_go_fuzzer` bridges a `testing.F` target to libFuzzer through
# go-118-fuzz-build, which does NOT build the package's test binary. It lifts
# the single _test.go file that declares the Fuzz function out into a normal
# package build and rewrites its `testing` import to a drop-in shim. Two rules
# follow, and both fail the build rather than degrading quietly:
#
#   1. A target must be self-contained in its own _test.go file. A helper that
#      lives in a sibling _test.go is undefined here, because that sibling is
#      never compiled. Keep the helper in the fuzz file; ordinary `go test`
#      still sees it, same package.
#   2. A target may use only the part of `testing` the shim implements. It has
#      T and F, but no TB interface, and its F has no Fatalf. A helper shared
#      between a Fuzz seeding scope and a Test should take no testing type at
#      all: return an error and let each caller report it.
#
# The package also has to be importable, so no target lives in `package main`.
#
# Both rules were found the hard way on 2026-09-03: FuzzDecodeContainerLogStream
# and FuzzComposeRequestValidate failed to build for exactly these reasons while
# passing every other tier. Nothing in internal/ outside _test.go files is
# rewritten for ClusterFuzzLite, and no fuzz body changed.
#
# The inventory here must stay identical to the one in
# quality-fuzz-nightly.yml, quality-fuzz-monthly.yml, ci-verify.yml and
# lefthook.yml. scripts/fuzz-tier-config-test.sh fails the build if it drifts.

cd "${SRC}/portwing"

module=github.com/codeswhat/portwing

# go-118-fuzz-build rewrites `func Fuzz*(f *testing.F)` into a libFuzzer entry
# point that imports github.com/AdamKorcz/go-118-fuzz-build/testing as a stand-in
# for testing.F. That import has to resolve against OUR go.mod, and the build
# fails with "no required module provides package .../go-118-fuzz-build/testing"
# without it. Verified 2026-09-03 in base-builder-go.
#
# The version is read off the generator binary in the image rather than pinned
# here or floated to @latest. Pinning skews the moment the image rebuilds with a
# newer generator; @latest skews the other way, when the image is older than the
# module. Reading the binary's own build info makes shim and generator the same
# revision by construction. This edits go.mod inside the throwaway container
# only, and nothing built here is ever released.
shim_module=github.com/AdamKorcz/go-118-fuzz-build
shim_version="$(go version -m "$(command -v go-118-fuzz-build)" |
	awk -v m="${shim_module}" '$1 == "mod" && $2 == m { print $3; exit }')"

if [ -z "${shim_version}" ]; then
	echo "build.sh: could not read the ${shim_module} version out of go-118-fuzz-build." >&2
	echo "build.sh: refusing to guess it — a mismatched shim breaks every target at once." >&2
	exit 1
fi

echo "build.sh: using ${shim_module}/testing@${shim_version} (from the image's generator)"
go get "${shim_module}/testing@${shim_version}"

# Go registers libFuzzer's coverage tables asynchronously. The engine must wait
# before touching them (golang/go#82127). Wrap the image's initializer so its
# existing signal-handler setup still runs after the wait. Compile without
# coverage instrumentation: this bridge runs before the tables are ready.
"${CC}" -c .clusterfuzzlite/initialize.c -o "${WORK}/cflite-initialize.o"
export CXXFLAGS="${CXXFLAGS} ${WORK}/cflite-initialize.o -Wl,--wrap=LLVMFuzzerInitialize"

# compile_native_go_fuzzer exits 0 and merely PRINTS "Could not find the
# function" when it cannot locate `func <name>(f *testing.F)`. Left alone that
# turns a renamed or deleted target into a silently shorter fuzzer list rather
# than a failed build, which is the failure this whole tier exists to notice.
# Assert the binary actually landed in $OUT.
build_fuzzer() {
	local pkg="$1"
	local fuzzer="$2"

	compile_native_go_fuzzer "${module}/${pkg}" "${fuzzer}" "${fuzzer}"

	if [ ! -x "${OUT}/${fuzzer}" ]; then
		echo "build.sh: nothing at ${OUT}/${fuzzer}." >&2
		echo "build.sh: compile_native_go_fuzzer could not find func ${fuzzer}(f *testing.F) in ${pkg}." >&2
		return 1
	fi
}

build_fuzzer internal/server FuzzParsePHC
build_fuzzer internal/server FuzzParseTrustedProxies
build_fuzzer internal/adapter FuzzParseImageRef
build_fuzzer internal/adapter/drydock FuzzParseLabels
build_fuzzer internal/mcp FuzzMCPHandler
build_fuzzer internal/protocol FuzzEnvelope
build_fuzzer internal/auth FuzzVerifyRequest
build_fuzzer internal/docker FuzzDecodeContainerLogStream
build_fuzzer internal/docker FuzzComposeRequestValidate
build_fuzzer internal/auth FuzzParseKeyLine
build_fuzzer internal/edge FuzzEdgeRequestPath
build_fuzzer internal/edge FuzzEdgeInboundFrames
build_fuzzer internal/auth FuzzPrecheckSignatureHeaders
build_fuzzer internal/adapter/drydock FuzzDrydockPayloads
build_fuzzer internal/docker FuzzComposeStackInputs
build_fuzzer internal/docker FuzzParseTimeoutHeader
build_fuzzer internal/server FuzzParseForwardedHop
build_fuzzer internal/audit FuzzParseCursor
build_fuzzer internal/config FuzzParseAllowlists
build_fuzzer internal/docker FuzzParseOperatorConfig
build_fuzzer internal/auth FuzzEnrollerServeHTTP
build_fuzzer internal/config FuzzParseSourceAllowlist
build_fuzzer internal/config FuzzSourceAllowlistAdmits
build_fuzzer internal/generic FuzzGenericFilterLabels
build_fuzzer internal/generic FuzzGenericContainerLogsQuery
build_fuzzer internal/docker FuzzIsExecRoute
build_fuzzer internal/docker FuzzIsLibpodRoute
build_fuzzer internal/docker FuzzStripAPIVersion
build_fuzzer internal/server FuzzReadonlyAllowed
build_fuzzer internal/edge FuzzExecDemuxer
build_fuzzer internal/config FuzzParseHostAllowlist
build_fuzzer internal/config FuzzParseOriginAllowlist
build_fuzzer internal/auth FuzzLoadReplayMarks
build_fuzzer internal/auth FuzzLoadRotationState
build_fuzzer internal/server FuzzServerKeyRotation
build_fuzzer internal/edge FuzzEdgeKeyRotationRequest
build_fuzzer internal/docker FuzzIsResourceRoute
build_fuzzer internal/docker FuzzParseRoute
build_fuzzer internal/sandbox FuzzDecodeComposeExecPolicy
build_fuzzer internal/docker FuzzComposeLoadRequest
build_fuzzer internal/docker FuzzComposeLoadResponse
build_fuzzer internal/docker FuzzRecoverComposeTxn
build_fuzzer internal/docker FuzzReadComposeOwner
build_fuzzer internal/docker FuzzParseProcStartTime
build_fuzzer internal/docker FuzzParseComposeVersion
build_fuzzer internal/docker FuzzLabelProjectName
build_fuzzer internal/docker FuzzRetainedStack
build_fuzzer internal/docker FuzzParseDisplaced
build_fuzzer internal/docker FuzzParseProcGroupState
build_fuzzer internal/mcp FuzzDecodeContainerLogTail
build_fuzzer internal/edge FuzzProxyConnectExchange
build_fuzzer internal/docker FuzzEventStreamDecode
build_fuzzer internal/docker FuzzRegistryServer
build_fuzzer internal/auth FuzzLoadOrCreateAgentID
build_fuzzer internal/audit FuzzServeExportQuery
build_fuzzer internal/config FuzzValidateEnrollCode
build_fuzzer internal/auth FuzzParsePrivateKeyPEM
build_fuzzer internal/docker FuzzParseProcStat
build_fuzzer internal/docker FuzzFoldStackKey

# No seeds are copied out of internal/*/testdata/fuzz/, even though every target
# is now required to ship one there. Go writes those files with a
# `go test fuzz v1` header and one quoted Go literal per argument; libFuzzer
# reads raw bytes, so copying them in as-is would hand every target a corpus of
# malformed inputs, and decoding them would need a per-signature decoder that
# silently rots the moment a target takes a second argument. This tier starts
# cold and builds its own corpus on the storage branch instead. Worth revisiting
# only if a target's coverage plateaus below what the Go engine reaches from the
# same seeds.
