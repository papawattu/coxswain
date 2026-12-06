# I286: the one-shot /coxswain/usage reader used by hack/agent-matrix-lab.sh
# (usage_reading). busybox provides wget; the Pod spec supplies the command
# (wget -qO- http://<proxy-ip>:9090/coxswain/usage) and the admitted-peer
# labels (namespace coxswain-system + control-plane=controller-manager, the
# P2b/ADR-0009 NetworkPolicy peer in loop_controller.go), so the read comes
# from an admitted source instead of the node (host curl is not admitted).
FROM busybox
