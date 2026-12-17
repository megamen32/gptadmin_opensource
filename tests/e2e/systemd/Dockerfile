FROM ubuntu:24.04
ENV container=docker DEBIAN_FRONTEND=noninteractive
RUN for attempt in 1 2 3; do \
      apt-get update && apt-get install -y --no-install-recommends \
        systemd systemd-sysv dbus curl ca-certificates python3 sudo util-linux iproute2 procps nginx \
      && break; \
      echo "apt attempt $attempt failed"; sleep 15; [ "$attempt" -lt 3 ]; \
    done \
    && systemctl disable nginx.service \
    && rm -rf /var/lib/apt/lists/* \
    && rm -f /lib/systemd/system/multi-user.target.wants/getty.target
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
