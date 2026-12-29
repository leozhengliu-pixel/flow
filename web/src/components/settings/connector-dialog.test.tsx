import { I18nProvider } from '@/i18n/i18n'
import {render,screen,within,waitFor} from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import {expect,it,vi} from 'vitest';
import {ConnectorMenu} from './connector-dialog';
it('selects Custom URL after a direct label match instead of a fuzzy hostname match',async()=>{
 const user=userEvent.setup();const choose=vi.fn();render(<ConnectorMenu onChoose={choose}/>);
 await user.click(screen.getByRole('button',{name:'Add connector'}));await user.type(screen.getByRole('searchbox',{name:'Search connectors'}),'Custom');await user.keyboard('{Enter}');
 expect(choose).toHaveBeenCalledWith('','');
});
it('opens a regional submenu with the keyboard and chooses the focused child',async()=>{
 const user=userEvent.setup();const choose=vi.fn();render(<ConnectorMenu onChoose={choose}/>);
 await user.click(screen.getByRole('button',{name:'Add connector'}));await user.type(screen.getByRole('searchbox',{name:'Search connectors'}),'Amplitude');await user.keyboard('{Enter}');
 const list=await screen.findByRole('listbox',{name:'Amplitude region'});
 await waitFor(()=>expect(within(list).getByRole('option',{name:'US'})).toHaveFocus());await user.keyboard('{ArrowDown}{Enter}');
 expect(choose).toHaveBeenCalledWith('Amplitude EU','https://mcp.eu.amplitude.com/mcp');
});
it('keeps Custom URL listed and highlighted when the search finds no connector',async()=>{
 const user=userEvent.setup();const choose=vi.fn();render(<ConnectorMenu onChoose={choose}/>);
 await user.click(screen.getByRole('button',{name:'Add connector'}));await user.type(screen.getByRole('searchbox',{name:'Search connectors'}),'zzqq');
 const options=screen.getAllByRole('option');
 expect(options.map(item=>item.textContent)).toEqual(['Custom URL…']);
 expect(options[0]).toHaveAttribute('aria-selected','true');
 expect(screen.queryByText('No connectors found')).not.toBeInTheDocument();
 await user.keyboard('{Enter}');
 expect(choose).toHaveBeenCalledWith('','');
});

it('renders connector counts and the configuration action in Chinese', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  render(<I18nProvider><ConnectorMenu onChoose={vi.fn()}/></I18nProvider>)
  await userEvent.setup().click(screen.getByRole('button', { name: '添加连接器' }))
  expect.soft(screen.queryByText('配置…')).toBeInTheDocument()
  expect(screen.getByText('2 个连接器')).toBeVisible()
})
