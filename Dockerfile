FROM gcr.io/distroless/static-debian13@sha256:58133991db06659feaabe0f4e97a35cebf15ef4ea08f8a4c6d2ee5f75e4aa6a0

ARG TARGETARCH
COPY dist/linux-${TARGETARCH}/maintenance-bot /usr/local/bin/maintenance-bot

VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/maintenance-bot"]
