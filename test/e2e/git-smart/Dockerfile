# T-118 e2e stand-in: smart-HTTP git server (`git http-backend` over CGI).
# debian bookworm because alpine's git package ships WITHOUT http-backend
# ("git: 'http-backend' is not a git command" — verified on git 2.56.1-r0).
# python3 is the CGI dispatcher, git the backend. Serves the bare repos
# unpacked into /srv by the pod entrypoint.
FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends git python3 \
    && rm -rf /var/lib/apt/lists/* \
    && { [ -e /usr/lib/git-core/git-http-backend ] || [ -e /usr/lib/git-core/http-backend ]; } \
    && echo "git http-backend present"
COPY serve.py /serve.py
ENV GIT_ROOT=/srv
EXPOSE 8000
CMD ["python3", "/serve.py"]
