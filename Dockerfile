FROM python:3.13-slim@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7

ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1
WORKDIR /app
RUN apt-get update && apt-get install -y --no-install-recommends libpq5 \
    && rm -rf /var/lib/apt/lists/*
COPY requirements.txt .
RUN python -m pip install --disable-pip-version-check --no-cache-dir \
    --only-binary=:all: --require-hashes -r requirements.txt
COPY beacon.py .
COPY private_promotion.py private_api.py private_canary.py private_ssm.py local_api.py local_operations.py local_postgres.py local_schema_version.py local_schema.sql legacy_readback.py .
COPY private_schema_release.json .
USER 65532:65532
ENTRYPOINT ["python", "-m", "beacon"]
