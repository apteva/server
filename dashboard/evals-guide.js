const sections=[...document.querySelectorAll('section')], links=[...document.querySelectorAll('nav a')], menu=document.querySelector('select'), boxes=sections.map(s=>s.querySelector('.checks input'));
const keys={evals:'apteva-evals-1'};
function load(group){
 try {const state=JSON.parse(localStorage.getItem(keys[group]));if(Array.isArray(state?.checks))return state}catch{}
 return {i:0,checks:[]}
}
function update(){
 let count=0;
 boxes.forEach((box,i)=>{
  if(box.checked)count++;
  links[i].classList.toggle('done',box.checked);
  links[i].querySelector('span').textContent=box.checked?'✓':String(i+1).padStart(2,'0');
 });
 document.querySelector('#fraction').textContent=count+' / '+sections.length;
 document.querySelector('progress').value=count;
}
function restore(){
 const states={evals:load('evals')};
 sections.forEach(({dataset:d},i)=>boxes[i].checked=!!states[d.group].checks[d.index]);update()
}
boxes.forEach((box,i)=>box.onchange=()=>{
 const {group,index}=sections[i].dataset, data=load(group);
 data.checks[index]=box.checked;
 try{localStorage.setItem(keys[group],JSON.stringify(data))}catch{}
 update()
});
window.addEventListener('storage',restore);restore();
document.querySelector('#reset').onclick=()=>{
 if(!confirm('Clear the checkmarks for this guide in this browser? Your scenarios, evaluations and runs stay unchanged.'))return;
 for(const key of Object.values(keys))try{localStorage.removeItem(key)}catch{}
 boxes.forEach(b=>b.checked=false);update()
};
let current=-1;
function follow(){
 const edge=parseInt(getComputedStyle(document.documentElement).scrollPaddingTop)+14;
 let i=0;
 while(i+1<sections.length&&sections[i+1].getBoundingClientRect().top<=edge)i++;
 if(innerHeight+scrollY>=document.documentElement.scrollHeight-2)i=sections.length-1;
 if(current===i)return;
 if(current>=0)links[current].removeAttribute('aria-current');
 current=i;links[i].setAttribute('aria-current','step');menu.value=sections[i].id;
 const side=document.querySelector('aside'),top=links[i].offsetTop;
 if(top<side.scrollTop||top+links[i].offsetHeight>side.scrollTop+side.clientHeight)side.scrollTop=top-side.clientHeight/2
}
menu.onchange=()=>{location.hash=menu.value;document.getElementById(menu.value).scrollIntoView()};
window.addEventListener('scroll',follow,{passive:true});window.addEventListener('resize',follow);window.addEventListener('load',follow);follow();
for(const button of document.querySelectorAll('.copy'))button.onclick=async()=>{
 const el=button.closest('.prompt').querySelector('.words');
 let copied=false;
 try{await navigator.clipboard.writeText(el.textContent);copied=true}catch{
 const sel=getSelection(),range=document.createRange();range.selectNodeContents(el);sel.removeAllRanges();sel.addRange(range);
 try{copied=document.execCommand('copy')}catch{}
 if(copied)sel.removeAllRanges()
 }
 button.textContent=copied?'Copied':'Select & copy';setTimeout(()=>button.textContent='Copy',2000)
};
let closed=[];window.onbeforeprint=()=>{closed=[...document.querySelectorAll('details:not([open])')];closed.forEach(d=>d.open=true)};window.onafterprint=()=>closed.forEach(d=>d.open=false);
document.querySelector('.print').onclick = () => window.print();
const rate = document.querySelector('#rate');
const critical = document.querySelector('#critical');
const verdict = document.querySelector('#verdict');
function grade() {
  const required = Math.ceil(3 * Number(rate.value) / 100);
  const passed = required <= 2 && !critical.checked;
  document.querySelector('#percent').textContent = rate.value + '%';
  verdict.toggleAttribute('data-fail', !passed);
  verdict.textContent = (passed ? 'Passed' : 'Failed') + ' · 2 of 3 passed · ' + required + ' required' +
    (critical.checked ? ' · Critical check failed' : '');
}
rate.oninput = critical.onchange = grade;
document.querySelector('#defaultRate').onclick = () => { rate.value = '66'; grade(); };
document.querySelector('#strictRate').onclick = () => { rate.value = '67'; grade(); };
grade();
