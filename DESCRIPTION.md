### S3 Layer Proxy

Original project description.

The S3 Layer Proxy provides the basic functionality of an S3 storage with a local layer that keeps writes away from the source. Under no circumstances are writes performed on the source.

Example:
- Client requests file a, which exists in the source -> the proxy fetches the file from the source and returns it to the client, either streamed or with intermediate storage
- Client requests file b, which does not exist in the source -> error
- Client writes file c, which does not exist in the source -> the proxy stores the file locally in its own file system and remembers that it exists
- Client then reads file c -> the proxy serves the client from its own layer
- Client writes file d, which exists in the source -> the proxy stores the file locally in its own file system and remembers that it exists
- Client then reads file d -> the proxy serves the client from its own layer

Tests:
- Docker image with SeaweedFS as source system
- Fill the source with random test data
- Query the proxy with different scenarios and check that the correct files are delivered
- Check whether data in the source system was modified
