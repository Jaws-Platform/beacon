FROM python:3.12-slim@sha256:5e2bdb1b0d542d5039cffb8181c65930093949194a65c365dfb1b0fe13a4fa5b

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
