

# docker build -t mgrast/shock .
# docker run --rm --name test -ti mgrast/shock /bin/ash

# Note the setcap Linux command will only succeed if run as root.
# This allows the shock-server to bind to port 80 if desired.
#setcap 'cap_net_bind_service=+ep' bin/shock-server

FROM node:20-alpine AS ui-builder
WORKDIR /build/clients
COPY clients/ .
RUN npm install && \
    cd shock-ts && npm run build && \
    cd ../shock-ui && npm run build

FROM golang:1.27-alpine AS builder

# git is needed for "git describe" in compile-server.sh (sets the version)
RUN apk add --no-cache git

ENV DIR=/go/src/github.com/MG-RAST/Shock
COPY . ${DIR}

# Copy built UI into the Go embed directory
COPY --from=ui-builder /build/clients/shock-ui/dist ${DIR}/shock-server/ui/dist

# compile (uses vendored dependencies via -mod=vendor)
RUN cd ${DIR} && ./compile-server.sh

# The runtime image holds the server binary and the boto3 S3 scripts only: no source tree, no .git, no Go toolchain.
# (The [Debug] trace summary endpoint needs "go" on PATH and reports that it is missing in this image.)
FROM alpine:3.25

ENV PYTHONUNBUFFERED=1

# boto3 comes from PyPI at a fixed version (the Alpine package lags behind and changes with the base image);
# pip is only needed for the install
RUN apk add --no-cache curl python3 && \
    apk add --no-cache --virtual .pip py3-pip && \
    pip install --no-cache-dir --break-system-packages boto3==1.45.2 botocore==1.45.2 s3transfer==0.19.4 && \
    apk del .pip && \
    if [ ! -e /usr/bin/python ]; then ln -sf python3 /usr/bin/python ; fi

# same place and PATH as in the former golang-based image, so "shock-server" still resolves by bare name
ENV PATH=/go/bin:$PATH
WORKDIR /go/bin
COPY --from=builder /go/bin/shock-server /go/bin/shock-server

# Put boto3 S3 scripts on PATH so exec.Command can find them by bare name
COPY --from=builder /go/src/github.com/MG-RAST/Shock/shock-server/plug-ins/boto-s3-upload.py /go/src/github.com/MG-RAST/Shock/shock-server/plug-ins/boto-s3-download.py /go/src/github.com/MG-RAST/Shock/shock-server/plug-ins/boto-s3-delete.py /usr/local/bin/

RUN chmod 755 /usr/local/bin/boto-s3-upload.py /usr/local/bin/boto-s3-download.py /usr/local/bin/boto-s3-delete.py && \
    mkdir -p /var/log/shock /usr/local/shock/data /etc/shock.d/ /var/cache/shock && touch /etc/shock.d/shock-server.conf

CMD ["/go/bin/shock-server"]
