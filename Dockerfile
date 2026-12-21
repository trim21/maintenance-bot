FROM gcr.io/distroless/static-debian13@sha256:4c2cd1dee442c9a99924a378c7c126fac8fef14771579ef567c3f2bdd7a5122a

ARG TARGETARCH
COPY dist/linux-${TARGETARCH}/maintenance-bot /usr/local/bin/maintenance-bot

VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/maintenance-bot"]
