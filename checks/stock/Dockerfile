# The official MatriX.152 release, the reference for "no worse than stock" comparisons.
FROM alpine:3.24
ADD --checksum=sha256:0bb8209079ce8a4babe0ff07f3b92cea01bfe93c8741ecdc1b62d6e250e457bb https://github.com/YouROK/TorrServer/releases/download/MatriX.152/TorrServer-linux-amd64 /usr/local/bin/torrserver
RUN chmod 0755 /usr/local/bin/torrserver && mkdir -p /state && chown 65532:65532 /state
USER 65532:65532
WORKDIR /state
EXPOSE 8090
ENTRYPOINT ["/usr/local/bin/torrserver", "--path", "/state", "--port", "8090"]
