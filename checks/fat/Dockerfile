ARG TAG
FROM torrserver-offline:${TAG} AS app
FROM alpine:3.24
RUN apk add --no-cache dosfstools su-exec util-linux
COPY --from=app /usr/local/bin/torrserver /usr/local/bin/torrserver
COPY --from=app /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY fat-entry.sh /fat-entry.sh
ENTRYPOINT ["sh", "/fat-entry.sh"]
