var Pr={large:"",medium:"",small:""};function ht(o){let e=new Set,n=[];for(let t of o){if(e.has(t.provider_key))continue;e.add(t.provider_key),n.push(t)}return n}function Ir(o){let e=new Map;for(let n of o){let t=n.project_id||"global",r=`${n.provider_key}:${t}`,i=e.get(r)||[];i.push(n),e.set(r,i)}return[...e.entries()]}
export{Pr,ht,Ir};

//# debugId=364B29A65BB28AD664756E2164756E21
//# sourceMappingURL=main-g71b3atq.js.map
