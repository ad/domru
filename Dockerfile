FROM --platform=$BUILDPLATFORM golang:alpine AS builder

RUN apk update && apk add --no-cache ca-certificates && update-ca-certificates

WORKDIR $GOPATH/src/app/
COPY . .
COPY domofon/config.json /config.json

ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT

RUN CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" GOARM="$(if [ "${TARGETARCH}" = "arm" ]; then echo "${TARGETVARIANT#v}"; fi)" go build -mod=vendor -ldflags='-w -s -extldflags "-static"' -a -o /go/bin/domru .

FROM alpine:latest

ARG BUILD_DATE
ARG BUILD_REF
ARG TARGETARCH

RUN apk add --no-cache ca-certificates ffmpeg \
    && update-ca-certificates \
    && mkdir -p /share/domofon \
    && chmod 700 /share/domofon \
    && touch /share/domofon/account.json \
    && chmod 600 /share/domofon/account.json

COPY --from=builder /go/bin/domru /go/bin/domru
COPY --from=builder /config.json /config.json

EXPOSE 18000

ENTRYPOINT ["/go/bin/domru"]

# Labels
LABEL \
    io.hass.name="Domofon addon" \
    io.hass.description="Domofon addon" \
    io.hass.arch=${TARGETARCH} \
    io.hass.type="addon" \
    maintainer="ad <github@apatin.ru>" \
    org.label-schema.description="Domofon addon" \
    org.label-schema.build-date=${BUILD_DATE} \
    org.label-schema.name="Domofon addon" \
    org.label-schema.schema-version="1.0" \
    org.label-schema.usage="https://github.com/ad/domru/blob/master/README.md" \
    org.label-schema.vcs-ref=${BUILD_REF} \
    org.label-schema.vcs-url="https://github.com/ad/domru/" \
    org.label-schema.vendor="HomeAssistant add-ons by ad" \
    org.opencontainers.image.source="https://github.com/ad/domru"
