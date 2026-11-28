FROM scratch
COPY bin/secret-reflector /secret-reflector
USER 65532:65532
ENTRYPOINT ["/secret-reflector"]
