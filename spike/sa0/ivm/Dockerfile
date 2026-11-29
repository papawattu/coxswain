# SA0: isolated-vm on agent-base (agents/Dockerfile), installed at a pinned version.
FROM local/coxswain/agent-base:sa0
WORKDIR /opt/ivm
RUN npm init -y >/dev/null && npm install --no-audit --no-fund isolated-vm@7.0.2 && npm cache clean --force
COPY ivm-test.mjs /opt/ivm/
USER 65532:65532
ENTRYPOINT ["node"]
