# The person's computer: an ordinary user, and polkit to ask for administrator rights.
FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends pkexec polkitd dbus iproute2 iputils-ping curl netcat-openbsd procps \
 && rm -rf /var/lib/apt/lists/* && useradd -m -u 1000 engineer && mkdir -p /run/dbus
