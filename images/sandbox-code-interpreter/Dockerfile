FROM python:3.12-slim

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    MPLBACKEND=Agg \
    HOME=/home/user

RUN apt-get update && apt-get install -y --no-install-recommends \
      inotify-tools ca-certificates git curl \
    && rm -rf /var/lib/apt/lists/* \
    && pip install --no-cache-dir \
      ipython==8.32.0 \
      matplotlib==3.10.0 \
      numpy==2.2.2 \
      pandas==2.2.3 \
      pillow==11.1.0 \
    && groupadd -g 1000 user \
    && useradd -m -u 1000 -g 1000 -s /bin/sh user \
    && mkdir -p /home/user && chown 1000:1000 /home/user

COPY berth_kerneld.py /usr/local/bin/berth_kerneld.py
RUN chmod 0755 /usr/local/bin/berth_kerneld.py

USER 1000:1000
WORKDIR /home/user
CMD ["/bin/sh", "-c", "sleep infinity"]
