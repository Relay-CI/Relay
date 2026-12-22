Docker stays the default engine. Station stays experimental.

## Fixed

- Starting, restarting or rolling back a Docker lane whose image is gone now says that the image is no longer on the server and that the lane must be deployed again. Before, it failed with "pull access denied ... may require docker login".

## Security

- Relay no longer looks up images it built itself (`relay/<app>`) on Docker Hub. If such an image was missing on the server, Docker could have downloaded and started an image that someone else published under the same name.

## If a lane shows this error

Deploy the lane again to rebuild its image. Start, restart and rollback cannot recreate it. Releases up to v0.1.142 could remove the image of a stopped lane during cleanup. v0.1.143 and later keep it.
