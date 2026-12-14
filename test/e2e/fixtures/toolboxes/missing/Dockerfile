# syntax=docker/dockerfile:1.7.1@sha256:a57df69d0ea827fb7266491f2813635de6f17269be881f696fbfdf2d83dda33e
# A toolbox image that does not contain the declared mountPath
# (/opt/missing-tool); the copier must fail with TOOLBOX_SOURCE_OPEN.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS build
RUN mkdir -p /out/opt/other-tool/bin && printf '#!/bin/sh\necho other\n' >/out/opt/other-tool/bin/other && chmod 0755 /out/opt/other-tool/bin/other

FROM scratch
COPY --from=build /out/ /
