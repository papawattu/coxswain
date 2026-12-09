# I286: the one-shot /coxswain/usage reader used by hack/agent-matrix-lab.sh
# (usage_reading). busybox provides wget; the Pod spec supplies the command
# (wget -qO- http://<proxy-ip>:9090/coxswain/usage) and the admitted-peer
# labels (namespace coxswain-system + control-plane=controller-manager, the
# P2b/ADR-0009 NetworkPolicy peer in loop_controller.go), so the read comes
# from an admitted source instead of the node (host curl is not admitted).
FROM busybox
# Provenance: the commit this image was built from and the build time, the
# same org.opencontainers.image.* labels as the operator and runner images
# (T-42); the build passes --build-arg GIT_SHA / IMAGE_CREATED.
ARG GIT_SHA=unknown
ARG IMAGE_CREATED=unknown
LABEL org.opencontainers.image.revision=$GIT_SHA
LABEL org.opencontainers.image.created=$IMAGE_CREATED
