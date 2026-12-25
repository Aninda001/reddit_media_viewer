FROM docker.io/library/debian:bookworm-slim

# Prebuilt Redlib v0.36.0 (Nachtalb fork, x86_64-unknown-linux-musl release
# asset). This binary is statically linked, so it runs in the Debian base image
# without requiring glibc or musl runtime libraries.
# wget is installed only to satisfy the compose healthcheck.
# Rollback image (musl v0.35.1): localhost/reddit_media_viewer_redlib:0.35.1-musl-backup
COPY redlib /usr/local/bin/redlib
RUN chmod +x /usr/local/bin/redlib \
    && apt-get update \
    && apt-get install -y --no-install-recommends wget \
    && rm -rf /var/lib/apt/lists/*

RUN groupadd -r redlib && useradd -r -g redlib -M -s /usr/sbin/nologin redlib
USER redlib

ENV REDLIB_SFW_ONLY=off

EXPOSE 28080

ENTRYPOINT ["/usr/local/bin/redlib"]
CMD ["--port", "28080"]
