// Read-only: perform the jrpc-oo handshake and print the server's component list. No other calls.
const url=process.argv[2];
const ws=new WebSocket(url);
const log=[];
const t=setTimeout(()=>{console.log(JSON.stringify({url,timeout:true,log},null,1));process.exit(1)},10000);
ws.onopen=()=>{const m={jsonrpc:'2.0',method:'system.listComponents',params:{'system.listComponents':true,'system.extension.dual-batch':true},id:1};log.push({out:m});ws.send(JSON.stringify(m));};
ws.onmessage=async e=>{
  const raw=typeof e.data==='string'?e.data:Buffer.from(await e.data.arrayBuffer()).toString();
  let msg; try{msg=JSON.parse(raw)}catch{log.push({in_raw:raw});return}
  log.push({in:msg});
  const msgs=Array.isArray(msg)?msg:[msg];
  for(const m of msgs){
    if(m.method==='system.listComponents'&&m.id!==undefined){ws.send(JSON.stringify({jsonrpc:'2.0',id:m.id,result:{'system.listComponents':true,'system.extension.dual-batch':true}}))}
    if(m.id===1&&(m.result||m.error)){clearTimeout(t);setTimeout(()=>{console.log(JSON.stringify({url,log},null,1));ws.close();process.exit(0)},500)}
  }
};
ws.onerror=e=>{console.log(JSON.stringify({url,error:String(e.message||e.type)}));process.exit(2)};
