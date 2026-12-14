# DASH-IF publishes its validator image to a private GHCR package. Build the
# released CLI from its immutable source revision instead, with both the base
# image and source archive pinned. The archive checksum makes a replaced or
# corrupted download fail before any validator code runs.
FROM eclipse-temurin:8-jre-jammy@sha256:d53aa7811eba390450721b1037978605992f5d9467c4af629384f23a49f78436

ARG DASHIF_REVISION=4f818a06ea10861e33e2f42ec24ce4026e4d938f
ENV DEBIAN_FRONTEND=noninteractive

# snapshot.ubuntu.com answers 5xx or times out for minutes at a time: five of
# the nightly's dashif runs from 2026-11-30 to 12-14 failed on it. apt backs off
# between retries, up to half a minute each.
RUN echo 'Acquire::Retries "8";' > /etc/apt/apt.conf.d/80-retries

RUN printf '%s\n' \
        'deb [check-valid-until=no] https://snapshot.ubuntu.com/ubuntu/20260829T000000Z jammy main universe' \
        'deb [check-valid-until=no] https://snapshot.ubuntu.com/ubuntu/20260829T000000Z jammy-updates main universe' \
        'deb [check-valid-until=no] https://snapshot.ubuntu.com/ubuntu/20260829T000000Z jammy-security main universe' \
        > /etc/apt/sources.list \
    && apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        g++ \
        gpac \
        make \
        php-cli \
        php-curl \
        php-xml \
        python3 \
    && rm -rf /var/lib/apt/lists/* \
    && curl --fail --location --silent --show-error \
        "https://github.com/Dash-Industry-Forum/DASH-IF-Conformance/archive/${DASHIF_REVISION}.tar.gz" \
        --output /tmp/dashif.tar.gz \
    && printf '%s  %s\n' \
        e59116c192da0cfb158539fcbdc58cb8319abdccd86139d9061b0db2947abc90 \
        /tmp/dashif.tar.gz \
        | sha256sum --check --strict \
    && mkdir -p /opt/dashif \
    && tar -xzf /tmp/dashif.tar.gz --strip-components=1 -C /opt/dashif \
    && rm /tmp/dashif.tar.gz \
    && python3 -c "from pathlib import Path; p=Path('/opt/dashif/DASH/mpdvalidator/schemas/DASH-MPD.xsd'); s=p.read_text(); old='http://www.w3.org/XML/2008/06/xlink.xsd'; assert s.count(old) == 1; p.write_text(s.replace(old, 'xlink.xsd'))" \
    && make -C /opt/dashif/ISOSegmentValidator/public/linux clean \
    && make -C /opt/dashif/ISOSegmentValidator/public/linux -j"$(nproc)"

LABEL org.opencontainers.image.source="https://github.com/Dash-Industry-Forum/DASH-IF-Conformance" \
      org.opencontainers.image.revision="$DASHIF_REVISION" \
      org.opencontainers.image.version="v2.4.1" \
      org.open-origin.base-image="eclipse-temurin:8-jre-jammy@sha256:d53aa7811eba390450721b1037978605992f5d9467c4af629384f23a49f78436" \
      org.open-origin.ubuntu-snapshot="20260829T000000Z"

WORKDIR /opt/dashif
ENTRYPOINT ["php", "/opt/dashif/Utils/Process_cli.php"]
