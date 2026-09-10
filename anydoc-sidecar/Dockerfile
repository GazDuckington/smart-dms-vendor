FROM node:22-slim

# Install pandoc (static binary from GitHub) + wkhtmltopdf (PDF via HTML path).
# Both are needed for the two-step conversion pipeline: anydoc→markdown→pandoc→target.
RUN apt-get update && apt-get install -y --no-install-recommends \
      wkhtmltopdf ca-certificates curl \
    && rm -rf /var/lib/apt/lists/* \
    && curl -fsSL https://github.com/jgm/pandoc/releases/download/3.6.4/pandoc-3.6.4-1-amd64.deb \
       -o /tmp/pandoc.deb \
    && dpkg -i /tmp/pandoc.deb && rm /tmp/pandoc.deb

WORKDIR /app
COPY package.json ./
RUN npm install --omit=dev
COPY server.mjs ./
ENV PORT=8082
EXPOSE 8082
USER node
CMD ["node", "server.mjs"]
