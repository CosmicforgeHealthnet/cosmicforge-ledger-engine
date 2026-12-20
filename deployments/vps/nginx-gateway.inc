# Included inside the http block of the shared nginx gateway. Replace API_DOMAIN.
# The upstream is a variable resolved per request, so the gateway still starts, and every other
# application keeps working, when this one is stopped.
server {
    listen 80;
    server_name API_DOMAIN;
    location ^~ /.well-known/acme-challenge/ { root /etc/letsencrypt/cufs-gateway/web; }
    location / { return 308 https://$host$request_uri; }
}
server {
    listen 443 ssl;
    server_name API_DOMAIN;
    ssl_certificate /etc/letsencrypt/live/API_DOMAIN/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/API_DOMAIN/privkey.pem;
    ssl_protocols TLSv1.2 TLSv1.3;
    # Evidence for a dispute is a file of up to 1 MB. The API itself limits every other request to 64 KB.
    client_max_body_size 1m;
    resolver 127.0.0.11 valid=10s;
    location / {
        set $cufs http://cufs-api:8080;
        proxy_pass $cufs;
        proxy_set_header Host $host;
        # The API limits password guessing by this address. Replace what the visitor sent; never pass it on.
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_read_timeout 25s;
    }
}
