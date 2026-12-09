# Build a partir da raiz do repositório: docker build -f python/Dockerfile .
FROM python:3.12-slim
WORKDIR /srv
COPY python/requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
COPY python/hub ./hub
COPY contract ./contract
ENV CONTRACT_DIR=/srv/contract PORT=8001 PYTHONUNBUFFERED=1
RUN useradd -m appuser
USER appuser
EXPOSE 8001
CMD ["python", "-m", "hub"]
