# amd64. BuildKit visits only the runtime and release selected by --target.
# Keep downloaded archives outside the final layers. Update URLs and SHA256s together.
FROM ubuntu:26.10 AS vulkan
RUN apt-get update && apt-get install -y --no-install-recommends \
    mesa-vulkan-drivers libvulkan1 libgomp1 libssl3t64 libbrotli1 \
    && rm -rf /var/lib/apt/lists/*
ENV HOME=/tmp

# Experimental opt-in CUDA runtime base, pinned to CUDA 12.8 (amd64).
FROM nvidia/cuda:12.8.2-runtime-ubuntu24.04@sha256:7e62235c5d6f22a57ec8ba51f1583634fdbbf4b08a15b42dc1a60f086145c210 AS cuda
RUN apt-get update && apt-get install -y --no-install-recommends \
    libgomp1 libssl3t64 libbrotli1 \
    && rm -rf /var/lib/apt/lists/*
ENV HOME=/tmp

FROM ubuntu:26.04 AS ollama-files
RUN apt-get update && apt-get install -y --no-install-recommends zstd
ADD --checksum=sha256:0d61d66c4a6a8866cac8dc5ffd7df12f1171fd0efd8823a6a7af3bf5a4f8c326 https://archive.archlinux.org/packages/o/ollama/ollama-0.40.24-1-x86_64.pkg.tar.zst /ollama.zst
ADD --checksum=sha256:f23ff84005b9618eacda1fe2fcffe0619718fcee97d4fe22ca510c2bc4081c7c https://archive.archlinux.org/packages/o/ollama-vulkan/ollama-vulkan-0.40.24-1-x86_64.pkg.tar.zst /vulkan.zst
RUN mkdir /dist && tar --zstd -xf /ollama.zst -C /dist usr/bin usr/lib && tar --zstd -xf /vulkan.zst -C /dist usr/lib

FROM vulkan AS ollama-vulkan
COPY --from=ollama-files /dist/usr/ /usr/
ENV HOME=/home/user OLLAMA_HOST=0.0.0.0 OLLAMA_VULKAN=1 OLLAMA_NOHISTORY=true OLLAMA_TMPDIR=/home/user/tmp LD_LIBRARY_PATH=/usr/lib/ollama
RUN LD_LIBRARY_PATH=/usr/lib/ollama ldd /usr/lib/ollama/vulkan/libggml-vulkan.so > /tmp/linked 2>&1 && ! grep -q "not found" /tmp/linked && rm /tmp/linked
USER 1000:100
ENTRYPOINT ["/usr/bin/ollama"]
CMD ["serve"]

# Opt-in Arch ROCm variant. Never resolves this base for a Vulkan build.
FROM archlinux:base AS ollama-rocm
RUN --mount=type=cache,target=/var/cache/pacman/pkg pacman -Syu --noconfirm ollama-rocm && rm -rf /var/lib/pacman/sync/*
ENV HOME=/home/user OLLAMA_HOST=0.0.0.0 OLLAMA_NOHISTORY=true OLLAMA_TMPDIR=/home/user/tmp ROCM_PATH=/opt/rocm PATH="${PATH}:/opt/rocm/bin"
USER 1000:100
ENTRYPOINT ["/usr/bin/ollama"]
CMD ["serve"]

# Experimental opt-in CUDA variant on the official Ollama image.
FROM ollama/ollama:0.40.24@sha256:f9a92abdf334d4b28a0f4549ba42b155382ed8cfb154e9a88411daa61fad8c60 AS ollama-cuda
ENV HOME=/home/user OLLAMA_HOST=0.0.0.0 OLLAMA_NOHISTORY=true OLLAMA_TMPDIR=/home/user/tmp LD_LIBRARY_PATH=/usr/lib/ollama:${LD_LIBRARY_PATH}
USER 1000:100
ENTRYPOINT ["/usr/bin/ollama"]
CMD ["serve"]

FROM ubuntu:26.04 AS prism-files
ADD --checksum=sha256:5be4dcf4ead3296da7f404bba6f1ba838298a88a87fe45c3b536006ef4fd3b53 https://github.com/PrismML-Eng/llama.cpp/releases/download/prism-b12368-cefef7c/llama-prism-b12368-cefef7c-bin-ubuntu-vulkan-x64.tar.gz /prism.tgz
RUN mkdir /runtime && tar -xzf /prism.tgz -C /runtime --strip-components=1 && test -x /runtime/llama-server

FROM vulkan AS prism-vulkan
COPY --from=prism-files /runtime/ /opt/llama/
ENV LD_LIBRARY_PATH=/opt/llama
USER 1000:100
ENTRYPOINT ["/bin/sh", "/opt/prism/start.sh"]

# Match the Prism release ABI, not the current Arch rolling HIP version.
FROM ubuntu:24.04 AS prism-hip-files
ADD --checksum=sha256:ae58abc686cfb943379865ae214b6130f9de284b5d131d573aa07fe1ead08ec3 https://github.com/PrismML-Eng/llama.cpp/releases/download/prism-b12368-cefef7c/llama-prism-b12368-cefef7c-bin-ubuntu-rocm-7.2-x64.tar.gz /prism.tgz
RUN mkdir /runtime && tar -xzf /prism.tgz -C /runtime --strip-components=1 && test -x /runtime/llama-server

FROM ubuntu:24.04 AS prism-rocm
ADD --checksum=sha256:2de99e2354646a90d9903e2a669fc4e36b02c1bbff7075c481e12d7edab2c88b https://repo.radeon.com/rocm/rocm.gpg.key /etc/apt/keyrings/rocm.asc
RUN chmod 644 /etc/apt/keyrings/rocm.asc && apt-get update && apt-get install -y --no-install-recommends ca-certificates libgomp1 libssl3t64 libbrotli1 \
 && echo 'deb [arch=amd64 signed-by=/etc/apt/keyrings/rocm.asc] https://repo.radeon.com/rocm/apt/7.2.4 noble main' > /etc/apt/sources.list.d/rocm.list \
 && apt-get update && apt-get install -y --no-install-recommends hipblas && rm -rf /var/lib/apt/lists/*
COPY --from=prism-hip-files /runtime/ /opt/llama/
ENV HOME=/tmp LD_LIBRARY_PATH=/opt/llama:/opt/rocm/lib
USER 1000:100
ENTRYPOINT ["/bin/sh", "/opt/prism/start.sh"]

# Experimental opt-in PrismML CUDA 12.8 build on the CUDA runtime base.
FROM ubuntu:26.04 AS prism-cuda-files
ADD --checksum=sha256:06abb10daa677ab2f98cb23237a3d8ef3565aa72710680d9c10659201402f3ec https://github.com/PrismML-Eng/llama.cpp/releases/download/prism-b12368-cefef7c/llama-prism-b12368-cefef7c-bin-linux-cuda-12.8-x64.tar.gz /prism.tgz
RUN mkdir /runtime && tar -xzf /prism.tgz -C /runtime --strip-components=1 && test -x /runtime/llama-server

FROM cuda AS prism-cuda
COPY --from=prism-cuda-files /runtime/ /opt/llama/
ENV LD_LIBRARY_PATH=/opt/llama:${LD_LIBRARY_PATH}
USER 1000:100
ENTRYPOINT ["/bin/sh", "/opt/prism/start.sh"]

FROM ubuntu:26.04 AS llamacpp-files
ADD --checksum=sha256:306f256beb5640c42adeb95170241b930535475a7345e756508d052f3b37f1d3 https://github.com/ggml-org/llama.cpp/releases/download/b13543/llama-b13543-bin-ubuntu-vulkan-x64.tar.gz /llama.tgz
RUN mkdir /runtime && tar -xzf /llama.tgz -C /runtime --strip-components=1 && test -x /runtime/llama-server

# Experimental opt-in llama.cpp CUDA 12.8 build on the CUDA runtime base.
FROM ubuntu:26.04 AS llamacpp-cuda-files
ADD --checksum=sha256:2295a4e6fb8d68216840941e1585492679c6b389f9987237babacda4fc7b7ee8 https://github.com/ggml-org/llama.cpp/releases/download/b13543/llama-b13543-bin-ubuntu-cuda-12.8-x64.tar.gz /llama.tgz
RUN mkdir /runtime && tar -xzf /llama.tgz -C /runtime --strip-components=1 && test -x /runtime/llama-server

FROM golang:1.27.5-alpine AS supervisor
WORKDIR /src
COPY router/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /router .

# One shared GPU stack. Only the selected model starts a server process.
FROM vulkan AS llm-vulkan
COPY --from=llamacpp-files /runtime/ /opt/llamacpp/
COPY --from=prism-files /runtime/ /opt/prism/
COPY --from=supervisor /router /router
USER 1000:100
ENTRYPOINT ["/router"]

FROM cuda AS llm-cuda
COPY --from=llamacpp-cuda-files /runtime/ /opt/llamacpp/
COPY --from=prism-cuda-files /runtime/ /opt/prism/
COPY --from=supervisor /router /router
USER 1000:100
ENTRYPOINT ["/router"]

# Upstream does not ship a matching Linux HIP build; Prism only on ROCm.
FROM prism-rocm AS llm-rocm
USER root
RUN mv /opt/llama /opt/prism
ENV AINODE_LLM_RUNTIME=prism LD_LIBRARY_PATH=/opt/prism:/opt/rocm/lib
COPY --from=supervisor /router /router
USER 1000:100
ENTRYPOINT ["/router"]
