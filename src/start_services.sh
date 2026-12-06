# Create CA file form env
echo -e $ROOT_CA_CERT > root_ca.crt
echo -e $SERVER_CERT > server.crt
echo -e $SERVER_KEY >  server.key

/opt/emqx/bin/emqx start
if [ -f /app/static/ui/index.html ]; then
	cd /app
fi
/opt/emqx/app-server
