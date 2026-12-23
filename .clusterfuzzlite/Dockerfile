# ClusterFuzzLite builder image for Portwing.
#
# Unlike OSS-Fuzz, ClusterFuzzLite copies the source in during `docker build`
# rather than cloning it here: the action clones the repo on the runner, checks
# out the ref under test, and builds this file with that checkout as context.
# The root `.dockerignore` therefore applies, which is what keeps `docs/`,
# `website/`, `node_modules/` and `.git/` out of the context.
#
# base-builder-go currently ships Go 1.25.0 while go.mod asks for 1.26.0 with
# `toolchain go1.27.2`. GOTOOLCHAIN is `auto` in this image, so the go command
# downloads go1.27.2 from the module proxy on first use. That is why
# proxy.golang.org and sum.golang.org are in the egress allow-lists of both
# ClusterFuzzLite workflows — without them the toolchain switch fails before a
# single fuzzer is built.
#
# Pinned by digest to match the convention in the repo's other Dockerfiles, and by the
# `ubuntu-24-04` tag so the builder stays on the same base OS as the two runtime
# images in .github/actions/cflite-*. A builder newer than the runner fails the
# bad-build check with `GLIBC_2.xx not found`, so all three move together.
# Renovate groups this digest with the two local runtime action digests.
# After a runtime action changes, refresh the workflow references to the
# commit containing the new runtime digests before verifying a fuzz run.
FROM gcr.io/oss-fuzz-base/base-builder-go:ubuntu-24-04@sha256:d3ae8375123de20f0aaf25f3799029f51d929ecc1c7eeb4f95f896985f9b0198

COPY . $SRC/portwing
COPY ./.clusterfuzzlite/build.sh $SRC/
WORKDIR $SRC/portwing