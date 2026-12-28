# The image of an app that brings no Dockerfile (qits-5522). The context is the release's worktree,
# and Dockerfile.dockerignore keeps all of it out but the finished app, which app-bundle.sh puts
# there: nothing is installed or built here.
FROM node:24-alpine
# deployments.yml's in-container health check needs curl, and busybox wget is not it.
RUN apk add --no-cache curl
WORKDIR /app
# Root's files, read-only to the process: it cannot rewrite its own code.
COPY --chown=root:root .qits-app/bundle/ ./
ENV NODE_ENV=production
ENV PORT=8080
EXPOSE 8080 443
USER 1000:0
CMD ["node", "server/server.mjs"]
