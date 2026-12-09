FROM python:3.12-slim
WORKDIR /srv
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
COPY mock_server.py .
RUN useradd -m appuser
USER appuser
EXPOSE 9000
CMD ["python", "mock_server.py", "--host", "0.0.0.0", "--port", "9000"]
