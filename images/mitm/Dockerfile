# Imagen del agente de captura: mitmproxy + iptables + kproxy-agent.
FROM mitmproxy/mitmproxy:11.0.2

USER root
RUN apt-get update \
 && apt-get install -y --no-install-recommends iptables \
 && rm -rf /var/lib/apt/lists/*

COPY kproxy-agent.py /usr/local/bin/kproxy-agent
RUN chmod 0755 /usr/local/bin/kproxy-agent

EXPOSE 15080 15081 15082
ENTRYPOINT ["python3", "/usr/local/bin/kproxy-agent"]
